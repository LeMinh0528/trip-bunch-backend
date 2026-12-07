package trip

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"tripbunch/backend/internal/platform/changelog"
)

// updateMember applies set (with $2 = arg when used) to one member, bumps its version and appends the
// change_log row of the trip (FR-SYNC-21).
func updateMember(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, set string, memberID uuid.UUID, arg any) error {
	args := []any{memberID}
	if arg != nil {
		args = append(args, arg)
	}
	var version int
	if err := tx.QueryRow(ctx, `UPDATE trip.trip_members SET `+set+`, updated_at = now(), version = version + 1
		WHERE id = $1 RETURNING version`, args...).Scan(&version); err != nil {
		return err
	}
	return changelog.Append(ctx, tx, tripID, "trip_members", memberID, "upsert", &version)
}

// freePlaceholderName returns base, or base + " (n)", not equal (case-insensitive, trimmed) to the shown
// name of any other active member: placeholder name, real member nickname, else account name (FR-MEM-04).
func (s *Service) freePlaceholderName(ctx context.Context, tx pgx.Tx, tripID, self uuid.UUID, base string) (string, error) {
	type other struct {
		UserID *uuid.UUID
		Name   *string
	}
	rows, _ := tx.Query(ctx, `
		SELECT user_id, display_name FROM trip.trip_members
		WHERE trip_id = $1 AND id <> $2 AND left_at IS NULL AND merged_into_member_id IS NULL`, tripID, self)
	others, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (other, error) {
		var o other
		return o, r.Scan(&o.UserID, &o.Name)
	})
	if err != nil {
		return "", err
	}
	taken := map[string]bool{}
	var noNickname []uuid.UUID
	for _, o := range others {
		if o.Name != nil {
			taken[key(*o.Name)] = true
		} else if o.UserID != nil {
			noNickname = append(noNickname, *o.UserID)
		}
	}
	if len(noNickname) > 0 {
		names, err := s.Users.DisplayNames(ctx, tx, noNickname)
		if err != nil {
			return "", err
		}
		for _, n := range names {
			taken[key(n)] = true
		}
	}

	base = strings.TrimSpace(base)
	for n := 1; ; n++ {
		name := base
		if n > 1 {
			suffix := fmt.Sprintf(" (%d)", n)
			name = cut(base, 50-utf8.RuneCountInString(suffix)) + suffix
		}
		if !taken[key(name)] {
			return name, nil
		}
	}
}

func key(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

// cut keeps at most n runes (display_name is varchar(50)).
func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return strings.TrimSpace(string(r[:n]))
	}
	return s
}

// RemoveUser is Trip's synchronous handler of user.user.deleted, run in the caller's transaction (FR-USER-09,
// FR-USER-15). The user's member rows stay active so expenses and balances do not change (AC-USER-03); their
// name now reads "Khách đã rời" / "Người dùng đã xoá" (user.DisplayNames). Per trip:
//   - Owner: the role goes to the earliest-joined active member who is a live account (not a placeholder,
//     not deleted); nobody left → the trip is soft-deleted like FR-TRIP-12 (purged 30 days later);
//   - otherwise the member row is bumped so other devices pull the new name.
//
// Pending join requests of the user are cancelled. Events carry actor nil = "Hệ thống".
func (s *Service) RemoveUser(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error {
	type membership struct {
		ID, TripID uuid.UUID
		Role       string
	}
	rows, _ := tx.Query(ctx, `
		SELECT m.id, m.trip_id, m.role FROM trip.trip_members m JOIN trip.trips t ON t.id = m.trip_id
		WHERE m.user_id = $1 AND m.left_at IS NULL AND t.deleted_at IS NULL
		ORDER BY m.trip_id FOR UPDATE OF m, t`, userID)
	ms, err := pgx.CollectRows(rows, pgx.RowToStructByPos[membership])
	if err != nil {
		return err
	}
	for _, m := range ms {
		if m.Role != "owner" {
			if err := updateMember(ctx, tx, m.TripID, `favorited_at = NULL`, m.ID, nil); err != nil {
				return err
			}
			continue
		}
		heir, err := s.heir(ctx, tx, m.TripID, userID)
		if err != nil {
			return err
		}
		if heir == nil {
			if err := s.softDelete(ctx, tx, m.TripID, nil); err != nil {
				return err
			}
			continue
		}
		// Demote first: the one-owner index allows one owner at a time.
		if err := updateMember(ctx, tx, m.TripID, `role = 'participant', favorited_at = NULL`, m.ID, nil); err != nil {
			return err
		}
		if err := publish(ctx, tx, m.TripID, "trip.member.owner_transferred", nil, *heir,
			map[string]any{"from_member_id": m.ID, "to_member_id": *heir}); err != nil {
			return err
		}
		if err := updateMember(ctx, tx, m.TripID, `role = 'owner'`, *heir, nil); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE trip.join_requests SET status = 'cancelled', decided_at = now()
		WHERE user_id = $1 AND status = 'pending'`, userID)
	return err
}

// heir returns the earliest-joined active real member of the trip, other than userID, whose account is not
// deleted; nil when there is none.
func (s *Service) heir(ctx context.Context, tx pgx.Tx, tripID, userID uuid.UUID) (*uuid.UUID, error) {
	type candidate struct{ ID, UserID uuid.UUID }
	rows, _ := tx.Query(ctx, `SELECT id, user_id FROM trip.trip_members
		WHERE trip_id = $1 AND user_id IS NOT NULL AND user_id <> $2 AND left_at IS NULL AND merged_into_member_id IS NULL
		ORDER BY joined_at, id`, tripID, userID)
	cs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[candidate])
	if err != nil || len(cs) == 0 {
		return nil, err
	}
	ids := make([]uuid.UUID, len(cs))
	for i, c := range cs {
		ids[i] = c.UserID
	}
	live, err := s.Users.Live(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	for _, c := range cs {
		if live[c.UserID] {
			return &c.ID, nil
		}
	}
	return nil, nil
}
