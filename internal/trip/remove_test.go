package trip

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/user"
)

// TestRemoveUser: the guest cleanup's Trip side (FR-USER-15), on a real Postgres (schema.sql loaded) inside a
// transaction that is rolled back. Skipped unless TEST_DATABASE_URL is set, e.g. the local DB of
// docs/operations/SETUP_LOCAL_ALPHA.md A7:
//
//	TEST_DATABASE_URL=postgres://tripbunch:tripbunch@localhost:5432/tripbunch?sslmode=disable go test ./internal/trip/
func TestRemoveUser(t *testing.T) {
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

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	id := func() uuid.UUID { return uuid.Must(uuid.NewV7()) }
	newUser := func(deleted bool) uuid.UUID {
		u := id()
		exec(`INSERT INTO "user".users (id, is_guest, display_name, deleted_at) VALUES ($1, true, 'G', CASE WHEN $2 THEN now() END)`, u, deleted)
		return u
	}
	newTrip := func() uuid.UUID {
		tr := id()
		exec(`INSERT INTO trip.trips (id, title, description, color, timezone, base_currency)
			VALUES ($1, 'T', 'D', 'blue', 'Asia/Ho_Chi_Minh', 'VND')`, tr)
		return tr
	}
	newMember := func(trip uuid.UUID, u *uuid.UUID, role string, joinedDaysAgo int) uuid.UUID {
		m := id()
		var name *string
		if u == nil {
			name = ptr("P")
		}
		exec(`INSERT INTO trip.trip_members (id, trip_id, user_id, display_name, role, joined_at)
			VALUES ($1, $2, $3, $4, $5, now() - make_interval(days => $6))`, m, trip, u, name, role, joinedDaysAgo)
		return m
	}

	guest, gone, lan, huy := newUser(false), newUser(true), newUser(false), newUser(false)

	shared := newTrip() // owner → earliest live real member (skips the placeholder and the deleted account)
	gm := newMember(shared, &guest, "owner", 10)
	newMember(shared, nil, "participant", 9)
	newMember(shared, &gone, "participant", 8)
	lanM := newMember(shared, &lan, "participant", 7)
	newMember(shared, &huy, "participant", 6)

	solo := newTrip() // only a placeholder besides the guest → soft-deleted, pending requests cancelled
	newMember(solo, &guest, "owner", 5)
	newMember(solo, nil, "participant", 4)
	exec(`INSERT INTO trip.join_requests (id, trip_id, user_id, display_name) VALUES ($1, $2, $3, 'x')`, id(), solo, huy)

	joined := newTrip() // participant → member kept active
	newMember(joined, &lan, "owner", 5)
	pm := newMember(joined, &guest, "participant", 4)

	asked := newTrip() // the guest's own pending request → cancelled
	newMember(asked, &lan, "owner", 5)
	exec(`INSERT INTO trip.join_requests (id, trip_id, user_id, display_name) VALUES ($1, $2, $3, 'x')`, id(), asked, guest)

	s := NewService(pool)
	s.Users = user.NewService(pool, nil, nil)
	if err := s.RemoveUser(ctx, tx, guest); err != nil {
		t.Fatal(err)
	}

	role := func(m uuid.UUID) (r string) {
		t.Helper()
		if err := tx.QueryRow(ctx, `SELECT role FROM trip.trip_members WHERE id = $1 AND left_at IS NULL`, m).Scan(&r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	if role(gm) != "participant" || role(lanM) != "owner" {
		t.Errorf("shared: guest %s, Lan %s; want participant, owner", role(gm), role(lanM))
	}
	var soloDeleted bool
	tx.QueryRow(ctx, `SELECT deleted_at IS NOT NULL FROM trip.trips WHERE id = $1`, solo).Scan(&soloDeleted)
	if !soloDeleted {
		t.Error("solo trip not soft-deleted")
	}
	if v := 0; tx.QueryRow(ctx, `SELECT version FROM trip.trip_members WHERE id = $1`, pm).Scan(&v) != nil || v != 2 || role(pm) != "participant" {
		t.Errorf("joined: member version %d, want 2 (bumped, still active)", v)
	}
	var pending int
	tx.QueryRow(ctx, `SELECT count(*) FROM trip.join_requests WHERE trip_id = ANY($1) AND status = 'pending'`, []uuid.UUID{solo, asked}).Scan(&pending)
	if pending != 0 {
		t.Errorf("%d pending requests left, want 0", pending)
	}
}
