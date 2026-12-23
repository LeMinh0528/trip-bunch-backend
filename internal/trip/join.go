package trip

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/changelog"
	"tripbunch/backend/internal/platform/db"
)

var errLinkInvalid = apperr.New(apperr.JoinLinkInvalid, "join link is invalid")

// GetJoinLink: the trip's fixed link, for Owner and Participants (FR-MEM-01, FR-MEM-19).
// Archived → 409 TRIP_LOCKED (no new members, AC-TRIP-33).
func (s *Service) GetJoinLink(ctx context.Context, actor auth.Actor, in TripRef) (JoinLink, error) {
	var out JoinLink
	err := s.read(ctx, func(tx pgx.Tx) error {
		if _, err := s.assertCan(ctx, tx, actor, in.TripID, "member.invite"); err != nil {
			return err
		}
		var token string
		if err := tx.QueryRow(ctx, `SELECT token FROM trip.trip_join_links WHERE trip_id = $1`, in.TripID).Scan(&token); err != nil {
			return err
		}
		out = s.joinURL(token)
		return nil
	})
	return out, err
}

type linkTrip struct {
	ID       uuid.UUID
	Archived bool
}

// tripByToken resolves a join token; unknown token or deleted trip → 410 JOIN_LINK_INVALID (AC-TRIP-03).
func tripByToken(ctx context.Context, tx pgx.Tx, token string, forUpdate bool) (linkTrip, error) {
	q := `SELECT t.id, t.archived_at IS NOT NULL FROM trip.trip_join_links l JOIN trip.trips t ON t.id = l.trip_id
		WHERE l.token = $1 AND t.deleted_at IS NULL`
	if forUpdate {
		q += ` FOR UPDATE OF t`
	}
	var t linkTrip
	err := tx.QueryRow(ctx, q, token).Scan(&t.ID, &t.Archived)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, errLinkInvalid
	}
	return t, err
}

// PreviewJoin: what SCR-016 shows before asking to join (FR-MEM-15): trip, Owner name, open placeholders,
// the caller's latest request and whether they are already a member. Archived trips stay viewable.
func (s *Service) PreviewJoin(ctx context.Context, actor auth.Actor, in JoinTokenRef) (JoinPreview, error) {
	var out JoinPreview
	err := s.read(ctx, func(tx pgx.Tx) error {
		lt, err := tripByToken(ctx, tx, in.Token, false)
		if err != nil {
			return err
		}
		out.Trip.ID, out.Trip.Archived = lt.ID, lt.Archived
		if err := tx.QueryRow(ctx, `SELECT title, icon, color, start_date::text, end_date::text FROM trip.trips WHERE id = $1`, lt.ID).
			Scan(&out.Trip.Title, &out.Trip.Icon, &out.Trip.Color, &out.Trip.StartDate, &out.Trip.EndDate); err != nil {
			return err
		}
		ms, err := s.members(ctx, tx, `trip_id = $1 AND left_at IS NULL AND merged_into_member_id IS NULL`, lt.ID)
		if err != nil {
			return err
		}
		out.OpenPlaceholders = []OpenPlaceholder{}
		for _, m := range ms {
			switch {
			case m.Role == "owner":
				out.OwnerName = m.DisplayName
			case m.IsPlaceholder:
				out.OpenPlaceholders = append(out.OpenPlaceholders, OpenPlaceholder{m.ID, m.DisplayName})
			}
			if m.UserID != nil && *m.UserID == actor.UserID {
				out.IsMember = true
			}
		}
		reqs, err := s.joinRequests(ctx, tx, `r.trip_id = $1 AND r.user_id = $2 ORDER BY r.created_at DESC LIMIT 1`, lt.ID, actor.UserID)
		if len(reqs) > 0 {
			out.MyRequest = &reqs[0]
		}
		return err
	})
	return out, err
}

// CreateJoinRequest: claim an open placeholder or ask with a new name (FR-MEM-15); one pending request
// per (trip, user) (FR-MEM-16). Archived → 409 TRIP_LOCKED (FR-MEM-18); already a member or already
// pending → 409 INVALID_TRANSITION; claimed placeholder → 409 PLACEHOLDER_TAKEN (FR-MEM-11).
func (s *Service) CreateJoinRequest(ctx context.Context, actor auth.Actor, in CreateJoinRequestInput) (JoinRequest, error) {
	if (in.ClaimMemberID == nil) == (in.DisplayName == nil) {
		return JoinRequest{}, apperr.Validation(map[string]string{"body": "send exactly one of claim_member_id, display_name"})
	}
	f := fields{}
	if in.DisplayName != nil {
		in.DisplayName = ptr(f.text("display_name", *in.DisplayName, 50))
	}
	if err := f.err(); err != nil {
		return JoinRequest{}, err
	}
	var out JoinRequest
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		lt, err := tripByToken(ctx, tx, in.Token, true)
		if err != nil {
			return err
		}
		if lt.Archived {
			return errLocked
		}
		var state string
		if err := tx.QueryRow(ctx, `SELECT CASE
				WHEN EXISTS (SELECT 1 FROM trip.trip_members WHERE trip_id = $1 AND user_id = $2 AND left_at IS NULL) THEN 'member'
				WHEN EXISTS (SELECT 1 FROM trip.join_requests WHERE trip_id = $1 AND user_id = $2 AND status = 'pending') THEN 'pending'
				ELSE '' END`, lt.ID, actor.UserID).Scan(&state); err != nil {
			return err
		}
		switch state {
		case "member":
			return apperr.New(apperr.InvalidTransition, "already a member of this trip")
		case "pending":
			return apperr.New(apperr.InvalidTransition, "a request is already waiting for the Owner")
		}
		if in.ClaimMemberID != nil {
			if err := s.checkClaimable(ctx, tx, lt.ID, *in.ClaimMemberID); err != nil {
				return err
			}
		} else if err := s.checkFreeName(ctx, tx, lt.ID, uuid.Nil, *in.DisplayName, "display_name"); err != nil {
			return err
		}
		id := uuid.Must(uuid.NewV7())
		if _, err := tx.Exec(ctx, `INSERT INTO trip.join_requests (id, trip_id, user_id, claim_member_id, display_name)
			VALUES ($1, $2, $3, $4, $5)`, id, lt.ID, actor.UserID, in.ClaimMemberID, in.DisplayName); err != nil {
			return err
		}
		// Realtime join_request.changed → the Owner's in-app banner (JOIN_FLOW J1). Push needs the worker (J2).
		if err := changelog.JoinRequestChanged(ctx, tx, lt.ID, id); err != nil {
			return err
		}
		out, err = s.joinRequest(ctx, tx, id)
		return err
	})
	return out, err
}

// checkClaimable: the member is a placeholder of this trip, still open (FR-MEM-11).
func (s *Service) checkClaimable(ctx context.Context, tx pgx.Tx, tripID, memberID uuid.UUID) error {
	m, err := s.tripMember(ctx, tx, tripID, memberID)
	if e, ok := apperr.As(err); ok && e.Code == apperr.NotFound {
		return apperr.Validation(map[string]string{"claim_member_id": "not a placeholder of this trip"})
	}
	if err != nil {
		return err
	}
	if !m.IsPlaceholder || !active(m) {
		return apperr.New(apperr.PlaceholderTaken, "this placeholder already has someone")
	}
	return nil
}

// ListJoinRequests: Owner sees requests, optionally by status, oldest first.
func (s *Service) ListJoinRequests(ctx context.Context, actor auth.Actor, in ListJoinRequestsInput) (JoinRequestList, error) {
	switch in.Status {
	case "", "pending", "approved", "rejected", "cancelled":
	default:
		return JoinRequestList{}, apperr.Validation(map[string]string{"status": "unknown value"})
	}
	var out JoinRequestList
	err := s.read(ctx, func(tx pgx.Tx) error {
		if _, err := s.assertCan(ctx, tx, actor, in.TripID, "join_request.list"); err != nil {
			return err
		}
		var err error
		out.Items, err = s.joinRequests(ctx, tx, `r.trip_id = $1 AND ($2 = '' OR r.status = $2) ORDER BY r.created_at`, in.TripID, in.Status)
		return err
	})
	return out, err
}

// CancelJoinRequest: the requester withdraws a pending request. Someone else's request → 404.
func (s *Service) CancelJoinRequest(ctx context.Context, actor auth.Actor, in JoinRequestRef) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		r, err := s.lockRequest(ctx, tx, in.RequestID)
		if err != nil {
			return err
		}
		if r.UserID != actor.UserID {
			return apperr.New(apperr.NotFound, "join request not found")
		}
		if r.Status != "pending" {
			return apperr.New(apperr.InvalidTransition, "request is "+r.Status)
		}
		if _, err := tx.Exec(ctx, `UPDATE trip.join_requests SET status = 'cancelled', decided_at = now() WHERE id = $1`, r.ID); err != nil {
			return err
		}
		return changelog.JoinRequestChanged(ctx, tx, r.TripID, r.ID) // drops off the Owner's pending list
	})
}

// ApproveJoinRequest: Owner accepts (FR-MEM-10, FR-MEM-17). Claim → the placeholder row gets the user
// (member_id unchanged, the placeholder name stays as nickname) and other pending claims of it are
// rejected with placeholder_taken (FR-MEM-11); new name → new Participant, name re-checked (FR-MEM-15,
// 422 keeps the request pending).
func (s *Service) ApproveJoinRequest(ctx context.Context, actor auth.Actor, in JoinRequestRef) (Member, error) {
	var out Member
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		r, err := s.lockRequest(ctx, tx, in.RequestID)
		if err != nil {
			return err
		}
		a, err := s.assertCan(ctx, tx, actor, r.TripID, "join_request.approve")
		if err != nil {
			return err
		}
		if r.Status != "pending" {
			return apperr.New(apperr.InvalidTransition, "request is "+r.Status)
		}
		var memberID uuid.UUID
		if r.ClaimMemberID != nil {
			if err := s.checkClaimable(ctx, tx, r.TripID, *r.ClaimMemberID); err != nil {
				return err
			}
			memberID = *r.ClaimMemberID
			if err := updateMember(ctx, tx, r.TripID, `user_id = $2, claimed_at = now()`, memberID, r.UserID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE trip.join_requests SET status = 'rejected', reject_reason = 'placeholder_taken',
				decided_by_member_id = $3, decided_at = now()
				WHERE claim_member_id = $1 AND status = 'pending' AND id <> $2`, memberID, r.ID, a.MemberID); err != nil {
				return err
			}
		} else {
			if err := s.checkFreeName(ctx, tx, r.TripID, uuid.Nil, *r.DisplayName, "display_name"); err != nil {
				return err
			}
			memberID = uuid.Must(uuid.NewV7())
			if err := insertMember(ctx, tx, r.TripID, memberID, &r.UserID, r.DisplayName, "participant"); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE trip.join_requests SET status = 'approved', approved_role = 'participant',
			decided_by_member_id = $2, decided_at = now() WHERE id = $1`, r.ID, a.MemberID); err != nil {
			return err
		}
		typ := "trip.member.joined"
		if r.ClaimMemberID != nil {
			typ = "trip.member.claimed"
		}
		if err := publish(ctx, tx, r.TripID, typ, &a.MemberID, memberID, map[string]any{"member_id": memberID, "user_id": r.UserID}); err != nil {
			return err
		}
		out, err = s.member(ctx, tx, memberID)
		return err
	})
	return out, err
}

// RejectJoinRequest: Owner declines (reason owner). Archived → 409 TRIP_LOCKED (FR-MEM-18).
func (s *Service) RejectJoinRequest(ctx context.Context, actor auth.Actor, in JoinRequestRef) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		r, err := s.lockRequest(ctx, tx, in.RequestID)
		if err != nil {
			return err
		}
		a, err := s.assertCan(ctx, tx, actor, r.TripID, "join_request.approve")
		if err != nil {
			return err
		}
		if r.Status != "pending" {
			return apperr.New(apperr.InvalidTransition, "request is "+r.Status)
		}
		_, err = tx.Exec(ctx, `UPDATE trip.join_requests SET status = 'rejected', reject_reason = 'owner',
			decided_by_member_id = $2, decided_at = now() WHERE id = $1`, r.ID, a.MemberID)
		return err
	})
}

type requestRow struct {
	ID, TripID, UserID uuid.UUID
	ClaimMemberID      *uuid.UUID
	DisplayName        *string
	Status             string
}

func (s *Service) lockRequest(ctx context.Context, tx pgx.Tx, id uuid.UUID) (requestRow, error) {
	var r requestRow
	err := tx.QueryRow(ctx, `SELECT id, trip_id, user_id, claim_member_id, display_name, status
		FROM trip.join_requests WHERE id = $1 FOR UPDATE`, id).
		Scan(&r.ID, &r.TripID, &r.UserID, &r.ClaimMemberID, &r.DisplayName, &r.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, apperr.New(apperr.NotFound, "join request not found")
	}
	return r, err
}

func (s *Service) joinRequest(ctx context.Context, tx pgx.Tx, id uuid.UUID) (JoinRequest, error) {
	rs, err := s.joinRequests(ctx, tx, `r.id = $1`, id)
	if err != nil || len(rs) == 0 {
		return JoinRequest{}, err
	}
	return rs[0], nil
}

// joinRequests loads requests (alias r) with the requester's account name and the claimed
// placeholder's name (shown even after it was taken, SCR-016).
func (s *Service) joinRequests(ctx context.Context, tx pgx.Tx, whereOrder string, args ...any) ([]JoinRequest, error) {
	rows, _ := tx.Query(ctx, `
		SELECT r.id, r.trip_id, r.user_id, r.claim_member_id, p.display_name, r.display_name, r.status, r.reject_reason,
			r.approved_role, r.decided_by_member_id, r.created_at, r.decided_at
		FROM trip.join_requests r LEFT JOIN trip.trip_members p ON p.id = r.claim_member_id
		WHERE `+whereOrder, args...)
	rs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (JoinRequest, error) {
		var r JoinRequest
		return r, row.Scan(&r.ID, &r.TripID, &r.UserID, &r.ClaimMemberID, &r.PlaceholderName, &r.DisplayName, &r.Status,
			&r.RejectReason, &r.ApprovedRole, &r.DecidedByMemberID, &r.CreatedAt, &r.DecidedAt)
	})
	if err != nil || len(rs) == 0 {
		return []JoinRequest{}, err
	}
	ids := make([]uuid.UUID, len(rs))
	for i, r := range rs {
		ids[i] = r.UserID
	}
	names, err := s.Users.DisplayNames(ctx, tx, ids)
	for i := range rs {
		rs[i].RequesterName = names[rs[i].UserID]
	}
	return rs, err
}
