package trip

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/user"
)

// TestMergeUser runs MergeUser on a real Postgres (schema.sql loaded) inside a transaction that is rolled
// back. Skipped unless TEST_DATABASE_URL is set, e.g. the local DB of docs/operations/SETUP_LOCAL_ALPHA.md A7:
//
//	TEST_DATABASE_URL=postgres://tripbunch:tripbunch@localhost:5432/tripbunch?sslmode=disable go test ./internal/trip/
func TestMergeUser(t *testing.T) {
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
	newUser := func(name string, guest bool) uuid.UUID {
		u := id()
		exec(`INSERT INTO "user".users (id, is_guest, display_name) VALUES ($1, $2, $3)`, u, guest, name)
		return u
	}
	newTrip := func() uuid.UUID {
		tr := id()
		exec(`INSERT INTO trip.trips (id, title, description, color, timezone, base_currency)
			VALUES ($1, 'T', 'D', 'blue', 'Asia/Ho_Chi_Minh', 'VND')`, tr)
		return tr
	}
	newMember := func(trip, u uuid.UUID, role string) uuid.UUID {
		m := id()
		exec(`INSERT INTO trip.trip_members (id, trip_id, user_id, role) VALUES ($1, $2, $3, $4)`, m, trip, u, role)
		return m
	}
	newRequest := func(trip, u uuid.UUID) uuid.UUID {
		r := id()
		exec(`INSERT INTO trip.join_requests (id, trip_id, user_id, display_name) VALUES ($1, $2, $3, 'x')`, r, trip, u)
		return r
	}

	guest := newUser("Minh", true)
	owner := newUser("Minh", false) // same account name → placeholder gets a suffix

	onlyGuest := newTrip() // guest owns it, owner is not a member
	gm1 := newMember(onlyGuest, guest, "owner")

	both := newTrip() // guest owns it, owner is a participant
	gm2 := newMember(both, guest, "owner")
	om2 := newMember(both, owner, "participant")

	bothRequested := newTrip() // both have a pending request → the guest's is cancelled
	newMember(bothRequested, newUser("Lan", false), "owner")
	gr3 := newRequest(bothRequested, guest)
	newRequest(bothRequested, owner)

	guestRequested := newTrip() // only the guest asked → the request moves
	newMember(guestRequested, newUser("Lan", false), "owner")
	gr4 := newRequest(guestRequested, guest)

	s := &Service{Users: user.NewService(nil, nil, nil)}
	if err := s.MergeUser(ctx, tx, guest, owner, "Minh"); err != nil {
		t.Fatal(err)
	}

	member := func(m uuid.UUID) (userID *uuid.UUID, name *string, role string) {
		t.Helper()
		if err := tx.QueryRow(ctx, `SELECT user_id, display_name, role FROM trip.trip_members WHERE id = $1`, m).
			Scan(&userID, &name, &role); err != nil {
			t.Fatal(err)
		}
		return
	}
	if u, _, role := member(gm1); u == nil || *u != owner || role != "owner" {
		t.Errorf("trip without owner: member = %v %s, want owner's user_id, owner", u, role)
	}
	if u, name, role := member(gm2); u != nil || name == nil || *name != "Minh (2)" || role != "participant" {
		t.Errorf("shared trip: guest member = %v %v %s, want placeholder \"Minh (2)\"", u, name, role)
	}
	if _, _, role := member(om2); role != "owner" {
		t.Errorf("shared trip: owner's member role = %s, want owner", role)
	}

	request := func(r uuid.UUID) (userID uuid.UUID, status string) {
		t.Helper()
		if err := tx.QueryRow(ctx, `SELECT user_id, status FROM trip.join_requests WHERE id = $1`, r).
			Scan(&userID, &status); err != nil {
			t.Fatal(err)
		}
		return
	}
	if _, status := request(gr3); status != "cancelled" {
		t.Errorf("duplicate request status = %s, want cancelled", status)
	}
	if u, status := request(gr4); u != owner || status != "pending" {
		t.Errorf("guest request = %v %s, want moved to owner, pending", u, status)
	}

	changes := func(trip uuid.UUID) (n int) {
		t.Helper()
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM platform.change_log WHERE trip_id = $1 AND entity = 'trip_members'`, trip).
			Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	if n := changes(onlyGuest); n != 1 {
		t.Errorf("change_log rows (trip without owner) = %d, want 1", n)
	}
	if n := changes(both); n != 2 {
		t.Errorf("change_log rows (shared trip) = %d, want 2 (placeholder + new owner)", n)
	}
}
