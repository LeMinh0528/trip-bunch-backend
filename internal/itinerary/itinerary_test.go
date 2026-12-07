package itinerary

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/trip"
	"tripbunch/backend/internal/user"
)

// Service-level tests on a real Postgres (TEST_DATABASE_URL, see internal/trip/remove_test.go). Rows are
// created through the services and deleted in t.Cleanup.

type env struct {
	t     *testing.T
	pool  *pgxpool.Pool
	trips *trip.Service
	s     *Service
}

func setup(t *testing.T) env {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	trips := trip.NewService(pool)
	trips.Users = user.NewService(pool, nil, nil)
	trips.PublicBaseURL = "https://tripbunchapp.com"
	s := NewService(pool, trips)
	trips.DatesChanged = s.DatesChanged
	return env{t, pool, trips, s}
}

func (e env) user(name string) auth.Actor {
	e.t.Helper()
	id := uuid.Must(uuid.NewV7())
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO "user".users (id, display_name) VALUES ($1, $2)`, id, name); err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { e.pool.Exec(context.Background(), `DELETE FROM "user".users WHERE id = $1`, id) })
	return auth.Actor{UserID: id, SessionID: uuid.Must(uuid.NewV7())}
}

// trip creates a trip owned by owner (dates optional) and returns it; cleaned up with everything under it.
func (e env) trip(owner auth.Actor, start, end *string, placeholders ...string) trip.TripCreated {
	e.t.Helper()
	in := trip.CreateTripInput{ID: uuid.Must(uuid.NewV7()), Title: "Đà Lạt", Description: "Hẹn 7h", Icon: "plane",
		Color: "blue", BaseCurrency: "VND", Timezone: "Asia/Ho_Chi_Minh", StartDate: start, EndDate: end, Placeholders: placeholders}
	e.t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM itinerary.place_votes WHERE place_id IN (SELECT id FROM itinerary.places WHERE trip_id = $1)`,
			`DELETE FROM itinerary.places WHERE trip_id = $1`,
			`DELETE FROM itinerary.trip_days WHERE trip_id = $1`,
			`DELETE FROM platform.change_log WHERE trip_id = $1`,
			`DELETE FROM trip.trip_join_links WHERE trip_id = $1`,
			`DELETE FROM trip.trip_members WHERE trip_id = $1`,
			`DELETE FROM trip.trips WHERE id = $1`,
		} {
			if _, err := e.pool.Exec(context.Background(), q, in.ID); err != nil {
				e.t.Errorf("cleanup %s: %v", q, err)
			}
		}
	})
	out, _, err := e.trips.CreateTrip(context.Background(), owner, in)
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

// participant adds u as a Participant of the trip (join flow is trip's own test).
func (e env) participant(tripID uuid.UUID, u auth.Actor) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO trip.trip_members (id, trip_id, user_id, role) VALUES ($1, $2, $3, 'participant')`,
		uuid.Must(uuid.NewV7()), tripID, u.UserID); err != nil {
		e.t.Fatal(err)
	}
}

func (e env) itinerary(a auth.Actor, tripID uuid.UUID) Itinerary {
	e.t.Helper()
	it, err := e.s.GetItinerary(context.Background(), a, TripRef{tripID})
	if err != nil {
		e.t.Fatal(err)
	}
	return it
}

func code(err error) apperr.Code {
	if e, ok := apperr.As(err); ok {
		return e.Code
	}
	if err != nil {
		return "OTHER: " + apperr.Code(err.Error())
	}
	return ""
}

func str(s string) *string { return &s }

func newPlace(tripID uuid.UUID, day *uuid.UUID, pos, name string) CreatePlaceInput {
	return CreatePlaceInput{TripID: tripID, ID: uuid.Must(uuid.NewV7()), DayID: day, Position: pos, Name: name}
}

func TestPlaces(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	owner, huy := e.user("Minh"), e.user("Huy")
	tr := e.trip(owner, str("2026-12-12"), str("2026-12-14"), "Lan", "Tú")
	e.participant(tr.Trip.ID, huy) // 4 active members: owner, 2 placeholders, Huy
	it := e.itinerary(owner, tr.Trip.ID)
	if len(it.Days) != 3 || it.Days[1].Date != "2026-12-13" {
		t.Fatalf("days = %+v, want 12..14", it.Days)
	}
	day2 := &it.Days[1].ID

	// Create + idempotent replay + other content under the same id.
	in := newPlace(tr.Trip.ID, day2, "a0", "Langbiang")
	in.EstimatedCosts = []EstimatedCost{{Label: str("Vé tham quan"), Amount: 150000, Currency: "VND", Type: "per_person"}}
	a, created, err := e.s.CreatePlace(ctx, owner, in)
	if err != nil || !created || a.Version != 1 || len(a.EstimatedCosts) != 1 || a.FromWishlist {
		t.Fatalf("create: %+v %v %v", a, created, err)
	}
	if again, created, err := e.s.CreatePlace(ctx, owner, in); err != nil || created || again.ID != a.ID {
		t.Fatalf("replay: %v %v", created, err)
	}
	other := in
	other.Name = "Khác"
	if _, _, err := e.s.CreatePlace(ctx, owner, other); code(err) != apperr.VersionConflict {
		t.Fatalf("replay with other content: %v, want VERSION_CONFLICT", err)
	}

	// Budget: AC-MAP-02 (150.000 per_person × 4 + 2.400.000 total = 3.000.000); a budget item needs a day.
	hotel := newPlace(tr.Trip.ID, day2, "a1", "Khách sạn")
	hotel.Kind = "budget_item"
	hotel.EstimatedCosts = []EstimatedCost{{Amount: 2400000, Currency: "VND", Type: "total"}}
	if _, _, err := e.s.CreatePlace(ctx, owner, hotel); err != nil {
		t.Fatal(err)
	}
	noDay := hotel
	noDay.ID, noDay.DayID = uuid.Must(uuid.NewV7()), nil
	if _, _, err := e.s.CreatePlace(ctx, owner, noDay); code(err) != apperr.ValidationFailed {
		t.Fatalf("budget item without day: %v, want 422 (AC-MAP-22)", err)
	}
	if b, err := e.s.GetBudget(ctx, owner, TripRef{tr.Trip.ID}); err != nil || b.Total != 3000000 || b.Days[1].Amount != 3000000 {
		t.Fatalf("budget = %+v %v, want 3.000.000 on day 2", b, err)
	}

	// Participant: own Wishlist place yes, into a day no; Owner moves it (AC-MAP-13).
	w, _, err := e.s.CreatePlace(ctx, huy, newPlace(tr.Trip.ID, nil, "b0", "Quán cà phê Tùng"))
	if err != nil || !w.FromWishlist {
		t.Fatalf("participant wishlist: %+v %v", w, err)
	}
	if _, _, err := e.s.CreatePlace(ctx, huy, newPlace(tr.Trip.ID, day2, "b1", "x")); code(err) != apperr.ForbiddenRole {
		t.Fatalf("participant into a day: %v, want 403", err)
	}
	move := UpdatePlaceInput{PlaceID: w.ID, Version: w.Version, DayID: trip.Opt[uuid.UUID]{Set: true, Val: day2}}
	if _, err := e.s.UpdatePlace(ctx, huy, move); code(err) != apperr.ForbiddenRole {
		t.Fatalf("participant moves to a day: %v, want 403", err)
	}
	if moved, err := e.s.UpdatePlace(ctx, owner, move); err != nil || moved.DayID == nil || !moved.FromWishlist {
		t.Fatalf("owner moves to a day: %+v %v", moved, err)
	}

	// Per-field merge (BR-MAP-02): a stale version merges other fields, conflicts on the same field.
	v2, err := e.s.UpdatePlace(ctx, owner, UpdatePlaceInput{PlaceID: a.ID, Version: 1, Name: trip.Opt[string]{Set: true, Val: str("Langbiang 2")}})
	if err != nil || v2.Version != 2 {
		t.Fatalf("rename: %v %v", v2.Version, err)
	}
	v3, err := e.s.UpdatePlace(ctx, owner, UpdatePlaceInput{PlaceID: a.ID, Version: 1, Note: trip.Opt[string]{Set: true, Val: str("mang áo khoác")}})
	if err != nil || v3.Version != 3 || v3.Name != "Langbiang 2" {
		t.Fatalf("stale note edit should merge: %+v %v", v3, err)
	}
	if _, err := e.s.UpdatePlace(ctx, owner, UpdatePlaceInput{PlaceID: a.ID, Version: 1, Name: trip.Opt[string]{Set: true, Val: str("x")}}); code(err) != apperr.VersionConflict {
		t.Fatalf("stale rename: %v, want VERSION_CONFLICT", err)
	}

	// Reorder touches only the moved place (AC-MAP-01).
	before := e.itinerary(owner, tr.Trip.ID)
	if _, err := e.s.UpdatePlace(ctx, owner, UpdatePlaceInput{PlaceID: w.ID, Version: 2, Position: trip.Opt[string]{Set: true, Val: str("a0V")}}); err != nil {
		t.Fatal(err)
	}
	after := e.itinerary(owner, tr.Trip.ID)
	for i, p := range after.Places {
		if p.ID != w.ID && p.Version != versionOf(before, p.ID) {
			t.Errorf("place %d version changed by a reorder of another place", i)
		}
	}

	// Delete: stale version → 409 and nothing deleted; then delete; deleting again is a no-op.
	if err := e.s.DeletePlace(ctx, owner, DeletePlaceInput{PlaceID: a.ID, Version: 1}); code(err) != apperr.VersionConflict {
		t.Fatalf("stale delete: %v", err)
	}
	if err := e.s.DeletePlace(ctx, owner, DeletePlaceInput{PlaceID: a.ID, Version: 3}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.DeletePlace(ctx, owner, DeletePlaceInput{PlaceID: a.ID, Version: 3}); err != nil {
		t.Fatalf("delete replay: %v", err)
	}
	if got := e.itinerary(owner, tr.Trip.ID); versionOf(got, a.ID) != 0 {
		t.Fatal("deleted place still listed")
	}
}

func versionOf(it Itinerary, id uuid.UUID) int {
	for _, p := range it.Places {
		if p.ID == id {
			return p.Version
		}
	}
	return 0
}

func TestVotes(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	owner, lan := e.user("Minh"), e.user("Lan")
	tr := e.trip(owner, str("2026-12-12"), nil)
	e.participant(tr.Trip.ID, lan)
	p, _, err := e.s.CreatePlace(ctx, lan, newPlace(tr.Trip.ID, nil, "a0", "Chợ đêm"))
	if err != nil {
		t.Fatal(err)
	}
	ref := PlaceRef{PlaceID: p.ID}
	for range 2 { // sent twice (network retry): one vote (AC-MAP-17)
		if err := e.s.VotePlace(ctx, lan, ref); err != nil {
			t.Fatal(err)
		}
	}
	var logged int
	e.pool.QueryRow(ctx, `SELECT count(*) FROM platform.change_log WHERE trip_id = $1 AND entity = 'place_votes'`, tr.Trip.ID).Scan(&logged)
	if it := e.itinerary(owner, tr.Trip.ID); len(it.Votes) != 1 || len(it.Votes[0].Votes) != 1 || logged != 1 {
		t.Fatalf("votes = %+v, change_log rows = %d; want 1 vote, 1 row", it.Votes, logged)
	}
	if err := e.s.UnvotePlace(ctx, lan, ref); err != nil {
		t.Fatal(err)
	}
	if it := e.itinerary(owner, tr.Trip.ID); len(it.Votes) != 0 {
		t.Fatalf("votes after unvote = %+v", it.Votes)
	}

	// A place in a day takes no vote (FR-MAP-11); AddDay on a trip without end date.
	day, err := e.s.AddDay(ctx, owner, TripRef{tr.Trip.ID})
	if err != nil || day.Date != "2026-12-13" {
		t.Fatalf("add day: %+v %v", day, err)
	}
	if _, err := e.s.UpdatePlace(ctx, owner, UpdatePlaceInput{PlaceID: p.ID, Version: 1, DayID: trip.Opt[uuid.UUID]{Set: true, Val: &day.ID}}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.VotePlace(ctx, lan, ref); code(err) != apperr.InvalidTransition {
		t.Fatalf("vote on a day place: %v, want INVALID_TRANSITION", err)
	}
}

func TestDatesChanged(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	owner := e.user("Minh")
	tr := e.trip(owner, str("2026-12-12"), str("2026-12-16"))
	it := e.itinerary(owner, tr.Trip.ID)
	day3, day4 := it.Days[2].ID, it.Days[3].ID

	evening := newPlace(tr.Trip.ID, &day4, "a0", "Chợ đêm")
	evening.PlannedStartTime, evening.PlannedDurationMin = str("18:00"), ptr(120)
	pe, _, _ := e.s.CreatePlace(ctx, owner, evening)
	pm, _, _ := e.s.CreatePlace(ctx, owner, newPlace(tr.Trip.ID, &day4, "a1", "Bảo tàng"))
	bi := newPlace(tr.Trip.ID, &day4, "a2", "Thuê xe")
	bi.Kind, bi.EstimatedCosts = "budget_item", []EstimatedCost{{Amount: 500000, Currency: "VND", Type: "total"}}
	pb, _, err := e.s.CreatePlace(ctx, owner, bi)
	if err != nil {
		t.Fatal(err)
	}

	update := func(version int, start, end *string) trip.TripUpdated {
		t.Helper()
		out, err := e.trips.UpdateTrip(ctx, owner, trip.UpdateTripInput{TripID: tr.Trip.ID, Version: version,
			StartDate: trip.Opt[string]{Set: true, Val: start}, EndDate: trip.Opt[string]{Set: true, Val: end}})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	dayOf := func(id uuid.UUID) *uuid.UUID {
		t.Helper()
		for _, p := range e.itinerary(owner, tr.Trip.ID).Places {
			if p.ID == id {
				return p.DayID
			}
		}
		t.Fatalf("place %s missing", id)
		return nil
	}

	// 5 → 3 days: day-4 places to the Wishlist (time kept, returned), budget item to day 3 (AC-MAP-03).
	out := update(tr.Trip.Version, str("2026-12-12"), str("2026-12-14"))
	if len(out.MovedToWishlist) != 2 || dayOf(pe.ID) != nil || dayOf(pm.ID) != nil {
		t.Fatalf("moved = %v", out.MovedToWishlist)
	}
	if d := dayOf(pb.ID); d == nil || *d != day3 {
		t.Fatalf("budget item day = %v, want day 3", d)
	}
	for _, p := range e.itinerary(owner, tr.Trip.ID).Places {
		if p.ID == pe.ID && (p.PlannedStartTime == nil || *p.PlannedStartTime != "18:00" || *p.PlannedDurationMin != 120) {
			t.Fatalf("moved place lost its time: %+v", p)
		}
	}

	// Shift the whole trip: same days (ids), new dates, nothing moves (AC-MAP-24).
	out = update(out.Version, str("2026-12-19"), str("2026-12-21"))
	it = e.itinerary(owner, tr.Trip.ID)
	if len(out.MovedToWishlist) != 0 || len(it.Days) != 3 || it.Days[2].ID != day3 || it.Days[2].Date != "2026-12-21" {
		t.Fatalf("shift: moved %v days %+v", out.MovedToWishlist, it.Days)
	}

	// No dates: no days, budget item kept without a day; dates again → it joins the last day.
	out = update(out.Version, nil, nil)
	if it := e.itinerary(owner, tr.Trip.ID); len(it.Days) != 0 || dayOf(pb.ID) != nil {
		t.Fatalf("no dates: days %d, budget item day %v", len(it.Days), dayOf(pb.ID))
	}
	if b, _ := e.s.GetBudget(ctx, owner, TripRef{tr.Trip.ID}); b.Total != 500000 {
		t.Fatalf("day-less budget item not in total: %+v", b)
	}
	update(out.Version, str("2026-12-01"), str("2026-12-02"))
	it = e.itinerary(owner, tr.Trip.ID)
	if d := dayOf(pb.ID); len(it.Days) != 2 || d == nil || *d != it.Days[1].ID {
		t.Fatalf("budget item after dates return: %v, days %+v", d, it.Days)
	}
}
