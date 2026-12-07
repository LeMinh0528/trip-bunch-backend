package expense

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/trip"
	"tripbunch/backend/internal/user"
)

// Service tests on a real Postgres (TEST_DATABASE_URL, see internal/trip/remove_test.go); rows are deleted in
// t.Cleanup.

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
	trips.BaseCurrency = s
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

// trip creates a trip (owner + placeholders) and returns its member ids sorted as strings (m1 < m2 < …).
func (e env) trip(owner auth.Actor, base string, placeholders ...string) (uuid.UUID, []string) {
	e.t.Helper()
	in := trip.CreateTripInput{ID: uuid.Must(uuid.NewV7()), Title: "Đà Lạt", Description: "Hẹn 7h", Icon: "plane",
		Color: "blue", BaseCurrency: base, Timezone: "Asia/Ho_Chi_Minh", Placeholders: placeholders}
	e.t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM expense.expenses WHERE trip_id = $1`,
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
	var ids []string
	for _, m := range out.Members {
		ids = append(ids, m.ID.String())
	}
	slices.Sort(ids)
	return in.ID, ids
}

func (e env) member(tripID uuid.UUID, a auth.Actor) string {
	e.t.Helper()
	id := uuid.Must(uuid.NewV7())
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO trip.trip_members (id, trip_id, user_id, role) VALUES ($1, $2, $3, 'participant')`,
		id, tripID, a.UserID); err != nil {
		e.t.Fatal(err)
	}
	return id.String()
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

func equal(tripID uuid.UUID, title string, amount int64, payer string, members ...string) CreateExpenseInput {
	in := CreateExpenseInput{TripID: tripID, ID: uuid.Must(uuid.NewV7()), Kind: "expense", Title: title, Amount: amount,
		Currency: "VND", Category: "food", SpentAt: time.Date(2026, 11, 10, 5, 0, 0, 0, time.UTC),
		Payers: []PayerInput{{payer, amount}}, SplitMethod: SplitEqual}
	for _, m := range members {
		in.Splits = append(in.Splits, SplitInput{MemberID: m})
	}
	return in
}

// The shared split vectors (testdata/vectors/split), run through CreateExpense: m1, m2, m3 = the trip's
// members in id order, as the vectors require.
func TestExpenseVectors(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	owner := e.user("Minh")
	files, _ := filepath.Glob("../../../testdata/vectors/split/*.json")
	trips := map[string][]string{}
	tripIDs := map[string]uuid.UUID{}
	for _, f := range files {
		raw, _ := os.ReadFile(f)
		var file struct {
			Cases []struct {
				Name     string       `json:"name"`
				Input    SplitRequest `json:"input"`
				Expected SplitResult  `json:"expected"`
			} `json:"cases"`
		}
		if err := json.Unmarshal(raw, &file); err != nil {
			t.Fatal(err)
		}
		for _, c := range file.Cases {
			base := c.Input.BaseCurrency
			if _, ok := trips[base]; !ok {
				tripIDs[base], trips[base] = e.trip(owner, base, "Lan", "Huy", "An", "Bình")
			}
			id := map[string]string{}
			for i, m := range trips[base] {
				id["m"+strconv.Itoa(i+1)] = m
			}
			in := CreateExpenseInput{TripID: tripIDs[base], ID: uuid.Must(uuid.NewV7()), Kind: "expense", Title: c.Name,
				Amount: c.Input.Amount, Currency: c.Input.Currency, Category: "other", SpentAt: time.Now(), SplitMethod: c.Input.SplitMethod}
			if c.Input.Currency != base {
				in.FxRate, in.FxSource = &c.Input.FxRate, ptr("manual")
			}
			for _, p := range c.Input.Payers {
				in.Payers = append(in.Payers, PayerInput{id[p.MemberID], p.Amount})
			}
			for _, sp := range c.Input.Splits {
				in.Splits = append(in.Splits, SplitInput{id[sp.MemberID], sp.InputValue})
			}
			got, _, err := e.s.CreateExpense(ctx, owner, in)
			if err != nil {
				t.Fatalf("%s: %v", c.Name, err)
			}
			if got.AmountBase != c.Expected.AmountBase || len(got.Splits) != len(c.Expected.Splits) || len(got.Payers) != len(c.Expected.Payers) {
				t.Fatalf("%s: got %+v want %+v", c.Name, got, c.Expected)
			}
			for i, w := range c.Expected.Splits {
				if g := got.Splits[i]; g.MemberID != id[w.MemberID] || g.Amount != w.Amount || g.AmountBase != w.AmountBase {
					t.Errorf("%s split %d: got %+v want %+v", c.Name, i, g, w)
				}
			}
			for i, w := range c.Expected.Payers {
				if g := got.Payers[i]; g.MemberID != id[w.MemberID] || g.AmountBase != w.AmountBase {
					t.Errorf("%s payer %d: got %+v want %+v", c.Name, i, g, w)
				}
			}
		}
	}
}

func TestExpenses(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	minh, huy := e.user("Minh"), e.user("Huy")
	tripID, ids := e.trip(minh, "VND", "Lan", "An")
	var me string
	if err := e.pool.QueryRow(ctx, `SELECT id::text FROM trip.trip_members WHERE trip_id = $1 AND user_id = $2`, tripID, minh.UserID).Scan(&me); err != nil {
		t.Fatal(err)
	}
	huyM := e.member(tripID, huy)

	// AC-EXP-01 + idempotent create.
	in := equal(tripID, "Ăn tối", 100000, me, ids...)
	ex, created, err := e.s.CreateExpense(ctx, minh, in)
	if err != nil || !created || ex.Version != 1 || ex.AmountBase != 100000 {
		t.Fatalf("create: %+v %v %v", ex, created, err)
	}
	if ex.Splits[0].Amount != 33334 || ex.Splits[1].Amount != 33333 || ex.Splits[2].Amount != 33333 || ex.Splits[0].MemberID != ids[0] {
		t.Errorf("AC-EXP-01 splits = %+v", ex.Splits)
	}
	if again, created, err := e.s.CreateExpense(ctx, minh, in); err != nil || created || again.ID != ex.ID {
		t.Errorf("replay: %v %v", created, err)
	}
	other := in
	other.Title = "Khác"
	if _, _, err := e.s.CreateExpense(ctx, minh, other); code(err) != apperr.VersionConflict {
		t.Errorf("conflicting replay: %v", err)
	}

	// Validation: AC-EXP-02, missing fx rate, non-member, transfer to self.
	pct := equal(tripID, "x", 1000, me, ids[:3]...)
	pct.SplitMethod = SplitPercent
	pct.Splits = []SplitInput{{ids[0], "50"}, {ids[1], "30"}, {ids[2], "15"}}
	if _, _, err := e.s.CreateExpense(ctx, minh, pct); code(err) != apperr.SplitSumMismatch {
		t.Errorf("AC-EXP-02: %v", err)
	}
	thb := equal(tripID, "Massage", 100000, me, ids...)
	thb.Currency = "THB"
	if _, _, err := e.s.CreateExpense(ctx, minh, thb); code(err) != apperr.ValidationFailed {
		t.Errorf("THB without rate: %v", err)
	}
	stranger := equal(tripID, "x", 1000, me, uuid.NewString())
	if _, _, err := e.s.CreateExpense(ctx, minh, stranger); code(err) != apperr.ValidationFailed {
		t.Errorf("non-member split: %v", err)
	}

	// AC-EXP-14: 1.000 THB at reference 720 → 720.000 VND.
	thb.FxRate, thb.FxSource = ptr("720"), ptr("reference")
	fx, _, err := e.s.CreateExpense(ctx, minh, thb)
	if err != nil || fx.AmountBase != 720000 || fx.FxRate != "720" || deref(fx.FxSource) != "reference" {
		t.Fatalf("AC-EXP-14: %+v %v", fx, err)
	}

	// Transfer: Minh gives Huy 500.000 (fund), not in total_spent.
	tr := CreateExpenseInput{TripID: tripID, ID: uuid.Must(uuid.NewV7()), Kind: "transfer", Title: "Đóng quỹ", Amount: 500000,
		Currency: "VND", Category: "other", SpentAt: time.Date(2026, 12, 3, 5, 0, 0, 0, time.UTC),
		Payers: []PayerInput{{me, 500000}}, SplitMethod: SplitExact, Splits: []SplitInput{{MemberID: huyM}}}
	if _, _, err := e.s.CreateExpense(ctx, minh, tr); err != nil {
		t.Fatalf("transfer: %v", err)
	}

	// AC-EXP-10: Huy (participant) cannot edit Minh's expense; update conflict; amount moves to the single payer.
	if _, err := e.s.UpdateExpense(ctx, huy, UpdateExpenseInput{ExpenseID: ex.ID, Version: 1, Title: ptr("x")}); code(err) != apperr.ForbiddenRole {
		t.Errorf("AC-EXP-10: %v", err)
	}
	up, err := e.s.UpdateExpense(ctx, minh, UpdateExpenseInput{ExpenseID: ex.ID, Version: 1, Amount: ptr[int64](90000)})
	if err != nil || up.Version != 2 || up.Payers[0].Amount != 90000 || up.Splits[0].Amount != 30000 || up.AmountBase != 90000 {
		t.Fatalf("update amount: %+v %v", up, err)
	}
	_, err = e.s.UpdateExpense(ctx, minh, UpdateExpenseInput{ExpenseID: ex.ID, Version: 1, Title: ptr("cũ")})
	if ae, ok := apperr.As(err); !ok || ae.Code != apperr.VersionConflict || ae.Details["current"].(Expense).Version != 2 {
		t.Errorf("stale update: %v", err)
	}
	revs, err := e.s.ListRevisions(ctx, huy, ExpenseRef{ex.ID})
	if err != nil || len(revs.Items) != 2 || revs.Items[0].Version != 1 {
		t.Errorf("revisions: %+v %v", revs, err)
	}

	// Summary: spent = 90.000 + 720.000, fund = 500.000, avg over 4 active members.
	sum, err := e.s.GetSummary(ctx, huy, TripRef{tripID})
	if err != nil || sum.TotalSpent != 810000 || sum.TotalFund != 500000 || sum.AvgPerPerson != 202500 || len(sum.Members) != 4 {
		t.Errorf("summary: %+v %v", sum, err)
	}
	st, err := e.s.GetStats(ctx, minh, TripRef{tripID})
	if err != nil || st.TotalSpent != 810000 || len(st.ByDay) != 1 || st.ByDay[0].Date != "2026-11-10" || st.ByMember[0].Amount != 810000 {
		t.Errorf("stats: %+v %v", st, err)
	}

	// AC-EXP-12 / AC-EXP-13 (no trip days: travel 0, expenses still counted).
	month, err := e.s.GetMyStats(ctx, minh, MyStatsInput{Period: "month", Date: "2026-11-14"})
	if err != nil || len(month.TotalsByCurrency) != 1 || month.TotalsByCurrency[0].MyPaid != 810000 || len(month.Buckets) != 30 || len(month.Trips) != 1 {
		t.Fatalf("my stats month: %+v %v", month, err)
	}
	week, err := e.s.GetMyStats(ctx, minh, MyStatsInput{Period: "week", Date: "2026-11-14", WeekStart: "mon"})
	if err != nil || len(week.Buckets) != 7 || week.Buckets[0].Start != "2026-11-09" || week.Buckets[1].MyPaid != 810000 {
		t.Errorf("my stats week: %+v %v", week.Buckets, err)
	}
	dec, _ := e.s.GetMyStats(ctx, minh, MyStatsInput{Period: "month", Date: "2026-12-14"})
	if len(dec.TotalsByCurrency) != 0 { // the transfer in December is not spending (AC-EXP-11)
		t.Errorf("AC-EXP-11: %+v", dec.TotalsByCurrency)
	}

	// BR-EXP-03 / AC-EXP-05: merge placeholder ids[?] (in splits) into Minh.
	var lan string
	for _, id := range ids {
		if id != me {
			lan = id
			break
		}
	}
	tx, _ := e.pool.Begin(ctx)
	defer tx.Rollback(ctx) // no-op after Commit; keeps a failed run from blocking the cleanup
	if err := e.s.MergeMember(ctx, tx, tripID, uuid.MustParse(lan), uuid.MustParse(me), uuid.MustParse(me)); err != nil {
		t.Fatal(err)
	}
	tx.Commit(ctx)
	merged, _ := e.s.GetExpense(ctx, minh, ExpenseRef{ex.ID})
	var total int64
	for _, sp := range merged.Splits {
		total += sp.Amount
		if sp.MemberID == lan {
			t.Errorf("merged member still in splits")
		}
	}
	if total != 90000 || len(merged.Splits) != 2 || merged.Version != 3 {
		t.Errorf("AC-EXP-05: %+v", merged)
	}

	// Sync snapshot sees the 3 live expenses; delete with a stale version conflicts, then succeeds, then is a no-op.
	tx, _ = e.pool.Begin(ctx)
	snap, err := e.s.SyncExpenses(ctx, tx, tripID, nil)
	tx.Rollback(ctx)
	if err != nil || len(snap) != 3 {
		t.Errorf("sync snapshot: %d %v", len(snap), err)
	}
	if err := e.s.DeleteExpense(ctx, minh, DeleteExpenseInput{ExpenseID: ex.ID, Version: 1}); code(err) != apperr.VersionConflict {
		t.Errorf("stale delete: %v", err)
	}
	if err := e.s.DeleteExpense(ctx, minh, DeleteExpenseInput{ExpenseID: ex.ID, Version: 3}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.DeleteExpense(ctx, minh, DeleteExpenseInput{ExpenseID: ex.ID, Version: 3}); err != nil {
		t.Errorf("delete replay: %v", err)
	}
	if _, err := e.s.GetExpense(ctx, minh, ExpenseRef{ex.ID}); code(err) != apperr.NotFound {
		t.Errorf("get deleted: %v", err)
	}

	// AC-EXP-03: settling locks writes. Base currency is now fixed (AC-TRIP-05).
	if err := e.s.CheckBaseCurrencyChange(ctx, mustTx(t, e), tripID); code(err) != apperr.ValidationFailed {
		t.Errorf("base currency guard: %v", err)
	}
	e.pool.Exec(ctx, `UPDATE trip.trips SET status = 'settling' WHERE id = $1`, tripID)
	if _, _, err := e.s.CreateExpense(ctx, minh, equal(tripID, "muộn", 1000, me, me)); code(err) != apperr.TripLocked {
		t.Errorf("AC-EXP-03: %v", err)
	}
}

func mustTx(t *testing.T, e env) pgx.Tx {
	t.Helper()
	tx, err := e.pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback(context.Background()) })
	return tx
}
