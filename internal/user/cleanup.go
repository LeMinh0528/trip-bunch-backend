package user

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"tripbunch/backend/internal/platform/db"
)

// GuestTTL: a guest with no session issued for this long is deleted (FR-USER-15, users.last_active_at).
const GuestTTL = 90 * 24 * time.Hour

// CleanupArgs is the daily periodic job of the guest cleanup (cmd/server).
type CleanupArgs struct{}

func (CleanupArgs) Kind() string { return "user.guest_cleanup" }

// CleanupWorker deletes stale guests. Any error makes River retry the whole job; guests already deleted are
// not picked again.
type CleanupWorker struct {
	river.WorkerDefaults[CleanupArgs]
	S *Service
}

func (w *CleanupWorker) Work(ctx context.Context, _ *river.Job[CleanupArgs]) error {
	n, err := w.S.CleanupGuests(ctx, time.Now().Add(-GuestTTL))
	slog.Info("guest cleanup", "deleted", n)
	return err
}

// CleanupGuests deletes every guest last active before cutoff, one transaction each, and returns how many.
// ponytail: one pass over all stale ids per run; page it if a day ever has more than a few thousand.
func (s *Service) CleanupGuests(ctx context.Context, cutoff time.Time) (int, error) {
	rows, _ := s.pool.Query(ctx, `SELECT id FROM "user".users
		WHERE is_guest AND deleted_at IS NULL AND last_active_at < $1`, cutoff) // users_guest_cleanup_idx
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		var deleted bool
		err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) (err error) {
			deleted, err = s.deleteStaleGuest(ctx, tx, id, cutoff)
			return err
		})
		if err != nil {
			return n, err
		}
		if deleted {
			n++
		}
	}
	return n, nil
}

// deleteStaleGuest deletes the guest like FR-USER-09 if it is still stale. The row lock serializes it with
// newSession: a guest who opens the app meanwhile either keeps the account (newer last_active_at) or finds
// it deleted and gets a fresh guest on "Dùng thử".
func (s *Service) deleteStaleGuest(ctx context.Context, tx pgx.Tx, id uuid.UUID, cutoff time.Time) (bool, error) {
	var stale bool
	err := tx.QueryRow(ctx, `SELECT true FROM "user".users
		WHERE id = $1 AND is_guest AND deleted_at IS NULL AND last_active_at < $2 FOR UPDATE`, id, cutoff).Scan(&stale)
	if err == pgx.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, s.deleteUser(ctx, tx, id)
}

// deleteUser is FR-USER-09 without the confirmation: Trip keeps the members and hands over owned trips
// (user.user.deleted, synchronous), then sessions are revoked, identities removed (the device_id / Google
// sub may sign up again as a new account) and the profile anonymized. DeleteMe will reuse it.
func (s *Service) deleteUser(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	if err := s.RemoveTrips(ctx, tx, id); err != nil {
		return err
	}
	for _, q := range []string{
		`UPDATE "user".sessions SET revoked_at = now() WHERE user_id = $1 AND revoked_at IS NULL`,
		`DELETE FROM "user".auth_identities WHERE user_id = $1`,
		`UPDATE "user".users SET deleted_at = now(), email = NULL, updated_at = now(), version = version + 1 WHERE id = $1`,
	} {
		if _, err := tx.Exec(ctx, q, id); err != nil {
			return err
		}
	}
	return nil
}

// Live returns which of ids are accounts that are not deleted (Trip picks a new Owner among them).
func (s *Service) Live(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	rows, _ := tx.Query(ctx, `SELECT id FROM "user".users WHERE id = ANY($1) AND deleted_at IS NULL`, ids)
	live, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	out := make(map[uuid.UUID]bool, len(live))
	for _, id := range live {
		out[id] = true
	}
	return out, err
}
