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

// MergeUser is Trip's synchronous handler of user.user.merged, run in the caller's transaction
// (FR-USER-14, BACKEND_CONTRACTS §2.7, SEQUENCE_DIAGRAMS §9). Every active membership and pending join
// request of the guest `from` moves to the account `to`:
//   - trip where `to` is not a member: the member row just changes user_id;
//   - trip where `to` already is a member: the guest's member becomes a placeholder named after the guest
//     (suffix " (2)", " (3)"… when the name is taken, FR-MEM-04); if the guest was Owner, `to`'s member
//     becomes Owner (a placeholder cannot own a trip). The Owner merges the placeholder later (FR-MEM-05);
//   - pending join request: moves to `to`, or is cancelled when `to` is already a member or has its own.
//
// member_id never changes, so Expense / Settlement need nothing. Each changed member gets a change_log row.
func (s *Service) MergeUser(ctx context.Context, tx pgx.Tx, from, to uuid.UUID, guestName string) error {
	type guestMember struct {
		ID, TripID uuid.UUID
		Role       string
		ToMemberID *uuid.UUID // `to`'s active member in the same trip
	}
	rows, _ := tx.Query(ctx, `
		SELECT g.id, g.trip_id, g.role, t.id
		FROM trip.trip_members g
		LEFT JOIN trip.trip_members t ON t.trip_id = g.trip_id AND t.user_id = $2 AND t.left_at IS NULL
		WHERE g.user_id = $1 AND g.left_at IS NULL
		ORDER BY g.trip_id
		FOR UPDATE OF g`, from, to)
	members, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (guestMember, error) {
		var m guestMember
		return m, r.Scan(&m.ID, &m.TripID, &m.Role, &m.ToMemberID)
	})
	if err != nil {
		return err
	}

	for _, m := range members {
		if m.ToMemberID == nil {
			if err := updateMember(ctx, tx, m.TripID, `user_id = $2`, m.ID, to); err != nil {
				return err
			}
			continue
		}
		name, err := s.freePlaceholderName(ctx, tx, m.TripID, m.ID, guestName)
		if err != nil {
			return err
		}
		// Placeholder first: it drops the owner role, so the one-owner index allows promoting `to` next.
		if err := updateMember(ctx, tx, m.TripID,
			`user_id = NULL, display_name = $2, role = 'participant', favorited_at = NULL`, m.ID, name); err != nil {
			return err
		}
		if m.Role == "owner" {
			if err := updateMember(ctx, tx, m.TripID, `role = 'owner'`, *m.ToMemberID, nil); err != nil {
				return err
			}
		}
	}

	// Cancel first: the pending unique index (trip_id, user_id) would reject moving a duplicate.
	if _, err := tx.Exec(ctx, `
		UPDATE trip.join_requests r SET status = 'cancelled', decided_at = now()
		WHERE r.user_id = $1 AND r.status = 'pending' AND (
			EXISTS (SELECT 1 FROM trip.trip_members m WHERE m.trip_id = r.trip_id AND m.user_id = $2 AND m.left_at IS NULL)
			OR EXISTS (SELECT 1 FROM trip.join_requests o WHERE o.trip_id = r.trip_id AND o.user_id = $2 AND o.status = 'pending'))`,
		from, to); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE trip.join_requests SET user_id = $2 WHERE user_id = $1 AND status = 'pending'`, from, to)
	return err
}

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
