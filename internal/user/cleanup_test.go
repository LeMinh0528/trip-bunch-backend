package user

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestDeleteStaleGuest (FR-USER-15) in a rolled-back transaction; TEST_DATABASE_URL as in trip/remove_test.go.
func TestDeleteStaleGuest(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)

	newGuest := func(daysIdle int, guest bool) uuid.UUID {
		u := uuid.Must(uuid.NewV7())
		if _, err := tx.Exec(ctx, `INSERT INTO "user".users (id, is_guest, display_name, last_active_at)
			VALUES ($1, $2, 'G', now() - make_interval(days => $3))`, u, guest, daysIdle); err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{
			`INSERT INTO "user".auth_identities (provider, provider_subject, user_id) VALUES ('device', $1::text, $1::uuid)`,
			`INSERT INTO "user".sessions (id, user_id, device_id, refresh_token_hash, family_id, expires_at)
				VALUES ($1::uuid, $1::uuid, 'd', decode(md5($1::text), 'hex'), $1::uuid, now() + interval '1 day')`,
		} {
			if _, err := tx.Exec(ctx, q, u); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		return u
	}
	stale, fresh, account := newGuest(91, true), newGuest(89, true), newGuest(200, false)

	var removed []uuid.UUID
	s := &Service{RemoveTrips: func(_ context.Context, _ pgx.Tx, id uuid.UUID) error { removed = append(removed, id); return nil }}
	cutoff := time.Now().Add(-GuestTTL)
	for _, u := range []uuid.UUID{stale, fresh, account} {
		if _, err := s.deleteStaleGuest(ctx, tx, u, cutoff); err != nil {
			t.Fatal(err)
		}
	}
	if len(removed) != 1 || removed[0] != stale {
		t.Fatalf("removed %v, want only the 91-day guest", removed)
	}
	var deleted, identities, live int
	tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE deleted_at IS NOT NULL) FROM "user".users WHERE id = ANY($1)`, []uuid.UUID{stale, fresh, account}).Scan(&deleted)
	tx.QueryRow(ctx, `SELECT count(*) FROM "user".auth_identities WHERE user_id = $1`, stale).Scan(&identities)
	tx.QueryRow(ctx, `SELECT count(*) FROM "user".sessions WHERE user_id = $1 AND revoked_at IS NULL`, stale).Scan(&live)
	if deleted != 1 || identities != 0 || live != 0 {
		t.Errorf("deleted %d, identities %d, live sessions %d; want 1, 0, 0", deleted, identities, live)
	}
}
