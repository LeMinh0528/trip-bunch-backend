package sync

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/chat"
	"tripbunch/backend/internal/expense"
	"tripbunch/backend/internal/itinerary"
	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/prep"
	"tripbunch/backend/internal/settlement"
	"tripbunch/backend/internal/trip"
	"tripbunch/backend/internal/user"
)

// Delta pull + realtime on a real Postgres (TEST_DATABASE_URL, see internal/trip/remove_test.go).
// Rows are created through trip.Service and deleted in t.Cleanup.

func setup(t *testing.T) (*Service, *trip.Service, *pgxpool.Pool) {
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
	itin := itinerary.NewService(pool, trips)
	trips.DatesChanged = itin.DatesChanged
	exp := expense.NewService(pool, trips)
	return NewService(pool, trips, itin, exp, settlement.NewService(pool, trips, exp), chat.NewService(pool, trips), prep.NewService(pool, trips)), trips, pool
}

func newUser(t *testing.T, pool *pgxpool.Pool, name string) auth.Actor {
	t.Helper()
	id := uuid.Must(uuid.NewV7())
	if _, err := pool.Exec(context.Background(), `INSERT INTO "user".users (id, display_name) VALUES ($1, $2)`, id, name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Exec(context.Background(), `DELETE FROM "user".users WHERE id = $1`, id) })
	return auth.Actor{UserID: id, SessionID: uuid.Must(uuid.NewV7())}
}

func newTrip(t *testing.T, trips *trip.Service, pool *pgxpool.Pool, owner auth.Actor, placeholders ...string) trip.TripCreated {
	t.Helper()
	in := trip.CreateTripInput{ID: uuid.Must(uuid.NewV7()), Title: "Đà Lạt", Description: "Hẹn 7h", Icon: "plane",
		Color: "blue", BaseCurrency: "VND", Timezone: "Asia/Ho_Chi_Minh", Placeholders: placeholders}
	t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM platform.change_log WHERE trip_id = $1`,
			`DELETE FROM trip.trip_join_links WHERE trip_id = $1`,
			`DELETE FROM trip.trip_members WHERE trip_id = $1`,
			`DELETE FROM trip.trips WHERE id = $1`,
		} {
			if _, err := pool.Exec(context.Background(), q, in.ID); err != nil {
				t.Errorf("cleanup %s: %v", q, err)
			}
		}
	})
	created, _, err := trips.CreateTrip(context.Background(), owner, in)
	if err != nil {
		t.Fatal(err)
	}
	return created
}

func code(err error) apperr.Code {
	if e, ok := apperr.As(err); ok {
		return e.Code
	}
	if err != nil {
		return apperr.Code("OTHER: " + err.Error())
	}
	return ""
}

func count(items []ChangeItem, entity string) int {
	n := 0
	for _, it := range items {
		if it.Entity == entity {
			n++
		}
	}
	return n
}

func TestGetChanges(t *testing.T) {
	s, trips, pool := setup(t)
	ctx := context.Background()
	owner := newUser(t, pool, "Minh")
	created := newTrip(t, trips, pool, owner, "An", "Bình")
	id := created.Trip.ID

	// Snapshot: trip + 3 members + the fx table, cursor = current seq.
	snap, err := s.GetChanges(ctx, owner, GetChangesInput{TripID: id})
	if err != nil {
		t.Fatal(err)
	}
	if count(snap.Items, "trips") != 1 || count(snap.Items, "trip_members") != 3 || count(snap.Items, "trip_fx_rates") != 1 || snap.HasMore {
		t.Fatalf("snapshot = %+v", snap)
	}
	if snap.NextCursor < 4 { // create logs the trip + 3 members
		t.Fatalf("snapshot cursor = %d", snap.NextCursor)
	}

	// Incremental: one title change → one trips item with the new data.
	title := "Đà Lạt 2"
	if _, err := trips.UpdateTrip(ctx, owner, trip.UpdateTripInput{TripID: id, Version: created.Trip.Version,
		Title: trip.Opt[string]{Set: true, Val: &title}}); err != nil {
		t.Fatal(err)
	}
	since := snap.NextCursor
	d, err := s.GetChanges(ctx, owner, GetChangesInput{TripID: id, Since: &since})
	if err != nil || len(d.Items) != 1 || d.Items[0].Entity != "trips" || d.Items[0].Data.(trip.Trip).Title != title || d.NextCursor != since+1 {
		t.Fatalf("delta = %+v, %v", d, err)
	}
	if v := d.Items[0].Version; v == nil || *v != 2 {
		t.Errorf("delta version = %v, want 2", v)
	}

	// Paging: 3 new placeholders, limit 2 → 2 items + has_more, then the last one.
	since = d.NextCursor
	for _, name := range []string{"C", "D", "E"} {
		if _, _, err := trips.AddPlaceholder(ctx, owner, trip.AddPlaceholderInput{TripID: id, ID: uuid.Must(uuid.NewV7()), DisplayName: name}); err != nil {
			t.Fatal(err)
		}
	}
	p1, err := s.GetChanges(ctx, owner, GetChangesInput{TripID: id, Since: &since, Limit: 2})
	if err != nil || len(p1.Items) != 2 || !p1.HasMore || p1.NextCursor != since+2 {
		t.Fatalf("page 1 = %+v, %v", p1, err)
	}
	p2, err := s.GetChanges(ctx, owner, GetChangesInput{TripID: id, Since: &p1.NextCursor, Limit: 2})
	if err != nil || len(p2.Items) != 1 || p2.HasMore || p2.Items[0].Entity != "trip_members" {
		t.Fatalf("page 2 = %+v, %v", p2, err)
	}
	// Nothing new: empty page, cursor unchanged.
	p3, err := s.GetChanges(ctx, owner, GetChangesInput{TripID: id, Since: &p2.NextCursor})
	if err != nil || len(p3.Items) != 0 || p3.NextCursor != p2.NextCursor {
		t.Fatalf("empty page = %+v, %v", p3, err)
	}

	// 410: cursor past the trip's seq (restored backup), and cursor older than the cleaned log.
	ahead := p2.NextCursor + 100
	if _, err := s.GetChanges(ctx, owner, GetChangesInput{TripID: id, Since: &ahead}); code(err) != apperr.CursorExpired {
		t.Errorf("cursor ahead: %v, want CURSOR_EXPIRED", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM platform.change_log WHERE trip_id = $1 AND seq <= 3`, id); err != nil {
		t.Fatal(err)
	}
	old := int64(1)
	if _, err := s.GetChanges(ctx, owner, GetChangesInput{TripID: id, Since: &old}); code(err) != apperr.CursorExpired {
		t.Errorf("cleaned cursor: %v, want CURSOR_EXPIRED", err)
	}
	kept := int64(3)
	if _, err := s.GetChanges(ctx, owner, GetChangesInput{TripID: id, Since: &kept}); err != nil {
		t.Errorf("cursor right before kept rows: %v", err)
	}

	// Not a member → 403; unknown trip → 404.
	stranger := newUser(t, pool, "Lạ")
	if _, err := s.GetChanges(ctx, stranger, GetChangesInput{TripID: id}); code(err) != apperr.ForbiddenRole {
		t.Errorf("stranger: %v, want FORBIDDEN_ROLE", err)
	}
	if _, err := s.GetChanges(ctx, owner, GetChangesInput{TripID: uuid.Must(uuid.NewV7())}); code(err) != apperr.NotFound {
		t.Errorf("unknown trip: %v, want NOT_FOUND", err)
	}
}

func TestRealtime(t *testing.T) {
	s, trips, pool := setup(t)
	owner := newUser(t, pool, "Minh")
	created := newTrip(t, trips, pool, owner)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hub := NewHub(s)
	go hub.Run(ctx)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hub.ServeWS(w, r.WithContext(auth.WithActor(r.Context(), owner)))
	}))
	defer srv.Close()

	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	if err := wsjson.Write(ctx, conn, RealtimeSubscribe{Type: "subscribe", TripID: created.Trip.ID}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // LISTEN connected and subscribe handled

	title := "Đà Lạt 3"
	if _, err := trips.UpdateTrip(ctx, owner, trip.UpdateTripInput{TripID: created.Trip.ID, Version: created.Trip.Version,
		Title: trip.Opt[string]{Set: true, Val: &title}}); err != nil {
		t.Fatal(err)
	}
	readCtx, readCancel := context.WithTimeout(ctx, 5*time.Second)
	defer readCancel()
	var msg struct {
		Type   string    `json:"type"`
		TripID uuid.UUID `json:"trip_id"`
		Entity string    `json:"entity"`
		Op     string    `json:"op"`
		Seq    int64     `json:"seq"`
		Data   struct {
			Title string `json:"title"`
		} `json:"data"`
	}
	if err := wsjson.Read(readCtx, conn, &msg); err != nil {
		t.Fatal(err)
	}
	if msg.Type != "trip.upserted" || msg.Entity != "trips" || msg.Op != "upsert" || msg.TripID != created.Trip.ID || msg.Data.Title != title || msg.Seq == 0 {
		t.Errorf("message = %+v", msg)
	}

	// A join request reaches the Owner as join_request.changed, outside change_log (JOIN_FLOW J1).
	t.Cleanup(func() { pool.Exec(context.Background(), `DELETE FROM trip.join_requests WHERE trip_id = $1`, created.Trip.ID) })
	phuc, name := newUser(t, pool, "Phúc"), "Phúc"
	token := created.JoinLink.URL[len(created.JoinLink.URL)-22:]
	req, err := trips.CreateJoinRequest(ctx, phuc, trip.CreateJoinRequestInput{Token: token, DisplayName: &name})
	if err != nil {
		t.Fatal(err)
	}
	var jr map[string]any
	if err := wsjson.Read(readCtx, conn, &jr); err != nil {
		t.Fatal(err)
	}
	if jr["type"] != "join_request.changed" || jr["id"] != req.ID.String() || jr["trip_id"] != created.Trip.ID.String() || jr["seq"] != nil || jr["data"] != nil {
		t.Errorf("join message = %v", jr)
	}
}

func TestItineraryChanges(t *testing.T) {
	s, trips, pool := setup(t)
	ctx := context.Background()
	owner := newUser(t, pool, "Minh")
	created := newTrip(t, trips, pool, owner)
	id := created.Trip.ID
	t.Cleanup(func() { // runs before newTrip's cleanup (LIFO)
		for _, q := range []string{
			`DELETE FROM itinerary.place_votes WHERE place_id IN (SELECT id FROM itinerary.places WHERE trip_id = $1)`,
			`DELETE FROM itinerary.places WHERE trip_id = $1`,
			`DELETE FROM itinerary.trip_days WHERE trip_id = $1`,
		} {
			if _, err := pool.Exec(context.Background(), q, id); err != nil {
				t.Errorf("cleanup %s: %v", q, err)
			}
		}
	})
	start := "2026-12-12"
	if _, err := trips.UpdateTrip(ctx, owner, trip.UpdateTripInput{TripID: id, Version: created.Trip.Version,
		StartDate: trip.Opt[string]{Set: true, Val: &start}}); err != nil {
		t.Fatal(err)
	}
	label := "Vé"
	p, _, err := s.itinerary.CreatePlace(ctx, owner, itinerary.CreatePlaceInput{TripID: id, ID: uuid.Must(uuid.NewV7()),
		Position: "a0", Name: "Chợ đêm", EstimatedCosts: []itinerary.EstimatedCost{{Label: &label, Amount: 50000, Currency: "VND", Type: "total"}}})
	if err != nil {
		t.Fatal(err)
	}
	ref := itinerary.PlaceRef{PlaceID: p.ID}
	if err := s.itinerary.VotePlace(ctx, owner, ref); err != nil {
		t.Fatal(err)
	}

	snap, err := s.GetChanges(ctx, owner, GetChangesInput{TripID: id})
	if err != nil {
		t.Fatal(err)
	}
	if count(snap.Items, "trip_days") != 1 || count(snap.Items, "places") != 1 || count(snap.Items, "place_votes") != 1 {
		t.Fatalf("snapshot = %+v", snap.Items)
	}
	for _, it := range snap.Items {
		if it.Entity == "places" && len(it.Data.(itinerary.Place).EstimatedCosts) != 1 {
			t.Errorf("snapshot place without its costs: %+v", it.Data)
		}
	}

	// Unvote → place_votes with an empty list (clients replace); delete → a places delete.
	since := snap.NextCursor
	if err := s.itinerary.UnvotePlace(ctx, owner, ref); err != nil {
		t.Fatal(err)
	}
	if err := s.itinerary.DeletePlace(ctx, owner, itinerary.DeletePlaceInput{PlaceID: p.ID, Version: p.Version}); err != nil {
		t.Fatal(err)
	}
	d, err := s.GetChanges(ctx, owner, GetChangesInput{TripID: id, Since: &since})
	if err != nil || len(d.Items) != 2 {
		t.Fatalf("delta = %+v, %v", d, err)
	}
	if v := d.Items[0]; v.Entity != "place_votes" || v.Op != "upsert" || len(v.Data.(itinerary.PlaceVotes).Votes) != 0 {
		t.Errorf("unvote item = %+v", v)
	}
	if v := d.Items[1]; v.Entity != "places" || v.Op != "delete" || v.Data != nil {
		t.Errorf("delete item = %+v", v)
	}
}
