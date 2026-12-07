package history

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"

	"tripbunch/backend/internal/expense"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/events"
	"tripbunch/backend/internal/settlement"
	"tripbunch/backend/internal/trip"
	"tripbunch/backend/internal/user"
)

// Writes through the real services with the River worker running in-process; the worker fills
// history.history_entries (TEST_DATABASE_URL, see internal/trip/remove_test.go). Rows are deleted in t.Cleanup.
func TestHistoryFromEvents(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	driver := riverpgxv5.New(pool)
	migrator, err := rivermigrate.New(driver, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		t.Fatal(err)
	}

	trips := trip.NewService(pool)
	trips.Users = user.NewService(pool, nil, nil)
	exp := expense.NewService(pool, trips)
	st := settlement.NewService(pool, trips, exp)
	trips.MemberRemoval, trips.StatusChanged = st, st.StatusChanged
	hist := NewService(pool, trips)

	workers := river.NewWorkers()
	river.AddWorker(workers, &Worker{S: hist})
	client, err := river.NewClient(driver, &river.Config{Workers: workers,
		Queues: map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: 4}}, FetchPollInterval: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	events.Outbox = client
	t.Cleanup(func() {
		events.Outbox = nil
		client.Stop(ctx)
	})

	uid := uuid.Must(uuid.NewV7())
	if _, err := pool.Exec(ctx, `INSERT INTO "user".users (id, display_name) VALUES ($1, 'Minh')`, uid); err != nil {
		t.Fatal(err)
	}
	minh := auth.Actor{UserID: uid, SessionID: uuid.Must(uuid.NewV7())}
	tripID := uuid.Must(uuid.NewV7())
	t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM river_job WHERE args->>'trip_id' = $1::text`,
			`DELETE FROM history.history_entries WHERE trip_id = $1`,
			`DELETE FROM settlement.settlements WHERE trip_id = $1`,
			`DELETE FROM expense.expenses WHERE trip_id = $1`,
			`DELETE FROM platform.change_log WHERE trip_id = $1`,
			`DELETE FROM trip.trip_status_history WHERE trip_id = $1`,
			`DELETE FROM trip.trip_join_links WHERE trip_id = $1`,
			`DELETE FROM trip.trip_members WHERE trip_id = $1`,
			`DELETE FROM trip.trips WHERE id = $1`,
		} {
			if _, err := pool.Exec(ctx, q, tripID); err != nil {
				t.Errorf("cleanup %s: %v", q, err)
			}
		}
		pool.Exec(ctx, `DELETE FROM "user".users WHERE id = $1`, uid)
	})

	created, _, err := trips.CreateTrip(ctx, minh, trip.CreateTripInput{ID: tripID, Title: "Đà Lạt", Description: "Hẹn 7h",
		Icon: "plane", Color: "blue", BaseCurrency: "VND", Timezone: "Asia/Ho_Chi_Minh", Placeholders: []string{"Lan"}})
	if err != nil {
		t.Fatal(err)
	}
	var me, lan string
	for _, m := range created.Members {
		if m.Role == "owner" {
			me = m.ID.String()
		} else {
			lan = m.ID.String()
		}
	}
	at := time.Now().Add(-2 * time.Hour) // offline write synced later (AC-HIS-06)
	ex, _, err := exp.CreateExpense(ctx, minh, expense.CreateExpenseInput{TripID: tripID, ClientAt: &at, ID: uuid.Must(uuid.NewV7()),
		Kind: "expense", Title: "Ăn tối", Amount: 800000, Currency: "VND", Category: "food", SpentAt: at,
		Payers: []expense.PayerInput{{MemberID: me, Amount: 800000}}, SplitMethod: expense.SplitEqual,
		Splits: []expense.SplitInput{{MemberID: me}, {MemberID: lan}}})
	if err != nil {
		t.Fatal(err)
	}
	title := "Ăn tối nướng"
	ex, err = exp.UpdateExpense(ctx, minh, expense.UpdateExpenseInput{ExpenseID: ex.ID, Version: ex.Version, Title: &title})
	if err != nil {
		t.Fatal(err)
	}
	if err := exp.DeleteExpense(ctx, minh, expense.DeleteExpenseInput{ExpenseID: ex.ID, Version: ex.Version}); err != nil {
		t.Fatal(err)
	}
	if _, err := trips.EndTrip(ctx, minh, trip.TripRef{TripID: tripID}); err != nil { // no balance → settled (FR-SET-12)
		t.Fatal(err)
	}

	// placeholder_added, expense created/updated/deleted, status planning→settling, all_paid, settling→settled.
	const want = 7
	var page HistoryPage
	for deadline := time.Now().Add(10 * time.Second); ; {
		if page, err = hist.List(ctx, minh, ListInput{TripID: tripID, Limit: 50}); err != nil {
			t.Fatal(err)
		}
		if len(page.Items) == want || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(page.Items) != want {
		t.Fatalf("history entries = %d, want %d: %+v", len(page.Items), want, page.Items)
	}
	types := map[string]HistoryEntry{}
	for _, h := range page.Items {
		types[h.Type] = h
	}
	c := types["expense.created"]
	if c.Category != "expense" || c.Data["title"] != "Ăn tối" || c.Data["amount"] != float64(800000) ||
		c.ActorMemberID == nil || c.ActorMemberID.String() != me || c.OccurredAt.After(time.Now().Add(-time.Hour)) {
		t.Errorf("AC-HIS-01/06 expense.created = %+v", c)
	}
	if u := types["expense.updated"]; u.Data["title"] != "Ăn tối nướng" || u.Data["before"].(map[string]any)["title"] != "Ăn tối" {
		t.Errorf("expense.updated = %+v", u)
	}
	if a := types["settlement.all_paid"]; a.Category != "settlement" || a.ActorMemberID != nil {
		t.Errorf("all_paid by Hệ thống = %+v", a)
	}
	if _, ok := types["member.placeholder_added"]; !ok {
		t.Error("member.placeholder_added missing")
	}
	for i := 1; i < len(page.Items); i++ {
		if page.Items[i].OccurredAt.After(page.Items[i-1].OccurredAt) {
			t.Fatal("not newest first")
		}
	}

	if p, _ := hist.List(ctx, minh, ListInput{TripID: tripID, Category: "expense"}); len(p.Items) != 3 {
		t.Errorf("category=expense: %d", len(p.Items))
	}
	mid := uuid.MustParse(me)
	if p, _ := hist.List(ctx, minh, ListInput{TripID: tripID, Member: &mid}); len(p.Items) != 5 {
		t.Errorf("member filter: %d, want 5 (all but the two system entries)", len(p.Items))
	}
	p1, _ := hist.List(ctx, minh, ListInput{TripID: tripID, Limit: 4})
	p2, _ := hist.List(ctx, minh, ListInput{TripID: tripID, Limit: 4, Cursor: *p1.NextCursor})
	if len(p1.Items) != 4 || len(p2.Items) != 3 || p2.NextCursor != nil {
		t.Errorf("paging: %d %v / %d %v", len(p1.Items), p1.NextCursor, len(p2.Items), p2.NextCursor)
	}

	// AC-HIS-05: the same event handled twice writes one entry.
	e := events.Event{EventID: uuid.Must(uuid.NewV7()), Type: "trip.trip.archived", TripID: tripID, EntityID: tripID, Data: map[string]any{}, OccurredAt: time.Now()}
	for range 2 {
		if err := hist.Record(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	pool.QueryRow(ctx, `SELECT count(*) FROM history.history_entries WHERE event_id = $1`, e.EventID).Scan(&n)
	if n != 1 {
		t.Errorf("AC-HIS-05: %d entries", n)
	}
}
