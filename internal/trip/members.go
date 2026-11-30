package trip

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/db"
)

// ListMembers returns every member of the trip, including those who left or were merged, so old
// expenses keep their names.
func (s *Service) ListMembers(ctx context.Context, actor auth.Actor, in TripRef) (MemberList, error) {
	var out MemberList
	err := s.read(ctx, func(tx pgx.Tx) error {
		if _, err := s.assertCan(ctx, tx, actor, in.TripID, "trip.view"); err != nil {
			return err
		}
		var err error
		out.Items, err = s.members(ctx, tx, `trip_id = $1`, in.TripID)
		return err
	})
	return out, err
}

// AddPlaceholder: Owner adds a named placeholder (FR-MEM-04). Idempotent on the client id: same id and
// name → replay (created = false, 200); same id, other content → 409 VERSION_CONFLICT.
func (s *Service) AddPlaceholder(ctx context.Context, actor auth.Actor, in AddPlaceholderInput) (out Member, created bool, err error) {
	f := fields{}
	if in.ID == uuid.Nil {
		f["id"] = "required"
	}
	in.DisplayName = f.text("display_name", in.DisplayName, 50)
	if err := f.err(); err != nil {
		return out, false, err
	}
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.assertCan(ctx, tx, actor, in.TripID, "member.add_placeholder")
		if err != nil {
			return err
		}
		existing, err := s.members(ctx, tx, `id = $1`, in.ID)
		if err != nil {
			return err
		}
		if len(existing) > 0 {
			m := existing[0]
			if m.TripID != in.TripID || m.Nickname == nil || *m.Nickname != in.DisplayName {
				return apperr.New(apperr.VersionConflict, "a different member already uses this id")
			}
			out = m
			return nil
		}
		if err := s.checkFreeName(ctx, tx, in.TripID, uuid.Nil, in.DisplayName, "display_name"); err != nil {
			return err
		}
		if err := insertMember(ctx, tx, in.TripID, in.ID, nil, &in.DisplayName, "participant"); err != nil {
			return err
		}
		if err := publish(ctx, tx, in.TripID, "trip.member.placeholder_added", &a.MemberID, in.ID,
			map[string]any{"member_id": in.ID, "name": in.DisplayName}); err != nil {
			return err
		}
		created = true
		out, err = s.member(ctx, tx, in.ID)
		return err
	})
	return out, created, err
}

// UpdateMember sets the caller's own nickname (no name check, null clears it), or the Owner renames a
// placeholder (FR-MEM-04 name rule, not null) (FR-MEM-09).
func (s *Service) UpdateMember(ctx context.Context, actor auth.Actor, in UpdateMemberInput) (Member, error) {
	var out Member
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.assertCan(ctx, tx, actor, in.TripID, "member.edit_self")
		if err != nil {
			return err
		}
		m, err := s.tripMember(ctx, tx, in.TripID, in.MemberID)
		if err != nil {
			return err
		}
		switch {
		case m.IsPlaceholder && a.Role != "owner", !m.IsPlaceholder && m.ID != a.MemberID:
			return errForbidden
		case !active(m):
			return apperr.New(apperr.InvalidTransition, "member is no longer in the trip")
		}
		if in.Version != m.Version {
			return &apperr.Error{Code: apperr.VersionConflict, Message: "member changed on the server", Details: map[string]any{"current": m}}
		}
		if !in.Nickname.Set {
			out = m
			return nil
		}
		f := fields{}
		var name *string
		if in.Nickname.Val != nil {
			name = ptr(f.text("nickname", *in.Nickname.Val, 50))
		} else if m.IsPlaceholder {
			f["nickname"] = "a placeholder needs a name"
		}
		if err := f.err(); err != nil {
			return err
		}
		if m.IsPlaceholder {
			if err := s.checkFreeName(ctx, tx, in.TripID, m.ID, *name, "nickname"); err != nil {
				return err
			}
		}
		if err := updateMember(ctx, tx, in.TripID, `display_name = $2`, m.ID, name); err != nil {
			return err
		}
		out, err = s.member(ctx, tx, m.ID)
		return err
	})
	return out, err
}

// tripMember loads a member and checks it belongs to the trip (404 otherwise).
func (s *Service) tripMember(ctx context.Context, tx pgx.Tx, tripID, memberID uuid.UUID) (Member, error) {
	m, err := s.member(ctx, tx, memberID)
	if err == nil && m.TripID != tripID {
		return Member{}, apperr.New(apperr.NotFound, "member not found")
	}
	return m, err
}

// RemoveMember: Owner removes an active member other than themself. Balance ≠ 0 while the trip is not
// settled → 409 MEMBER_HAS_BALANCE through the Settlement port (FR-MEM-06).
func (s *Service) RemoveMember(ctx context.Context, actor auth.Actor, in MemberRef) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.assertCan(ctx, tx, actor, in.TripID, "member.remove")
		if err != nil {
			return err
		}
		m, err := s.tripMember(ctx, tx, in.TripID, in.MemberID)
		if err != nil {
			return err
		}
		if m.ID == a.MemberID {
			return apperr.Validation(map[string]string{"member_id": "the Owner leaves after transferring ownership"})
		}
		if !active(m) {
			return apperr.New(apperr.InvalidTransition, "member is no longer in the trip")
		}
		return s.leave(ctx, tx, in.TripID, a.Status, m.ID, a.MemberID, "trip.member.removed")
	})
}

// LeaveTrip: a member leaves (FR-MEM-07); the Owner must transfer ownership first.
func (s *Service) LeaveTrip(ctx context.Context, actor auth.Actor, in TripRef) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.assertCan(ctx, tx, actor, in.TripID, "member.leave")
		if err != nil {
			return err
		}
		if a.Role == "owner" {
			return apperr.New(apperr.InvalidTransition, "the Owner must transfer ownership before leaving")
		}
		return s.leave(ctx, tx, in.TripID, a.Status, a.MemberID, a.MemberID, "trip.member.left")
	})
}

func (s *Service) leave(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, status string, memberID, actor uuid.UUID, event string) error {
	if status != "settled" && s.MemberRemoval != nil {
		if err := s.MemberRemoval.CheckMemberRemoval(ctx, tx, tripID, memberID); err != nil {
			return err
		}
	}
	if err := publish(ctx, tx, tripID, event, &actor, memberID, map[string]any{"member_id": memberID}); err != nil {
		return err
	}
	// Favorites go with the membership (FR-TRIP-18).
	return updateMember(ctx, tx, tripID, `left_at = now(), favorited_at = NULL`, memberID, nil)
}

// TransferOwner: Owner hands the role to another active real member (FR-MEM-08: always one Owner).
func (s *Service) TransferOwner(ctx context.Context, actor auth.Actor, in TransferOwnerInput) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.assertCan(ctx, tx, actor, in.TripID, "trip.transfer_owner")
		if err != nil {
			return err
		}
		m, err := s.tripMember(ctx, tx, in.TripID, in.MemberID)
		notFound := false
		if e, ok := apperr.As(err); ok && e.Code == apperr.NotFound {
			notFound, err = true, nil
		}
		if err != nil {
			return err
		}
		if notFound || m.IsPlaceholder || !active(m) || m.ID == a.MemberID {
			return apperr.Validation(map[string]string{"member_id": "must be another active member who is not a placeholder"})
		}
		// Demote first: the one-owner index allows one owner at a time.
		if err := updateMember(ctx, tx, in.TripID, `role = 'participant'`, a.MemberID, nil); err != nil {
			return err
		}
		if err := publish(ctx, tx, in.TripID, "trip.member.owner_transferred", &a.MemberID, m.ID,
			map[string]any{"from_member_id": a.MemberID, "to_member_id": m.ID}); err != nil {
			return err
		}
		return updateMember(ctx, tx, in.TripID, `role = 'owner'`, m.ID, nil)
	})
}

// MergePlaceholder: Owner merges placeholder MemberID into the real member UserMemberID (FR-MEM-05,
// SEQUENCE_DIAGRAMS §8). One transaction: Expense and Settlement move their rows (trip.member.merged,
// synchronous), the placeholder gets merged_into_member_id and its pending claims are rejected.
func (s *Service) MergePlaceholder(ctx context.Context, actor auth.Actor, in MergePlaceholderInput) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.assertCan(ctx, tx, actor, in.TripID, "member.merge")
		if err != nil {
			return err
		}
		from, err := s.tripMember(ctx, tx, in.TripID, in.MemberID)
		if err != nil {
			return err
		}
		if !from.IsPlaceholder || !active(from) {
			return apperr.Validation(map[string]string{"member_id": "must be an active placeholder"})
		}
		to, err := s.tripMember(ctx, tx, in.TripID, in.UserMemberID)
		if e, ok := apperr.As(err); ok && e.Code == apperr.NotFound {
			return apperr.Validation(map[string]string{"user_member_id": "must be an active member of this trip"})
		}
		if err != nil {
			return err
		}
		if to.IsPlaceholder || !active(to) {
			return apperr.Validation(map[string]string{"user_member_id": "must be an active member who is not a placeholder"})
		}
		if s.MemberMerged != nil {
			if err := s.MemberMerged(ctx, tx, in.TripID, from.ID, to.ID, a.MemberID); err != nil {
				return err
			}
		}
		if err := updateMember(ctx, tx, in.TripID, `merged_into_member_id = $2, favorited_at = NULL`, from.ID, to.ID); err != nil {
			return err
		}
		if err := publish(ctx, tx, in.TripID, "trip.member.merged", &a.MemberID, from.ID,
			map[string]any{"from_member_id": from.ID, "to_member_id": to.ID, "name": from.DisplayName}); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE trip.join_requests SET status = 'rejected', reject_reason = 'placeholder_taken',
			decided_by_member_id = $2, decided_at = now() WHERE claim_member_id = $1 AND status = 'pending'`, from.ID, a.MemberID)
		return err
	})
}

// UnassignMember: Owner turns a wrongly claimed member back into the placeholder it was (FR-MEM-12);
// member_id and data stay, the person is out of the trip and may join again. Not when settled.
func (s *Service) UnassignMember(ctx context.Context, actor auth.Actor, in MemberRef) (Member, error) {
	var out Member
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.assertCan(ctx, tx, actor, in.TripID, "member.unassign")
		if err != nil {
			return err
		}
		m, err := s.tripMember(ctx, tx, in.TripID, in.MemberID)
		if err != nil {
			return err
		}
		if m.ClaimedAt == nil || m.IsPlaceholder || m.Role == "owner" || !active(m) {
			return apperr.Validation(map[string]string{"member_id": "only a claimed placeholder can be unassigned"})
		}
		// Back to a named placeholder: its shown name, suffixed if another member took it meanwhile.
		name, err := s.freePlaceholderName(ctx, tx, in.TripID, m.ID, m.DisplayName)
		if err != nil {
			return err
		}
		if err := updateMember(ctx, tx, in.TripID,
			`user_id = NULL, claimed_at = NULL, display_name = $2, favorited_at = NULL`, m.ID, name); err != nil {
			return err
		}
		if err := publish(ctx, tx, in.TripID, "trip.member.unassigned", &a.MemberID, m.ID,
			map[string]any{"member_id": m.ID, "user_id": m.UserID, "name": name}); err != nil {
			return err
		}
		out, err = s.member(ctx, tx, m.ID)
		return err
	})
	return out, err
}
