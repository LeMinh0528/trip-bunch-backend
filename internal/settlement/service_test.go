package settlement

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/expense"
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
	exp   *expense.Service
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
	exp := expense.NewService(pool, trips)
	s := NewService(pool, trips, exp)
	trips.MemberRemoval, trips.StatusChanged = s, s.StatusChanged
	trips.MemberMerged = func(ctx context.Context, tx pgx.Tx, tripID, from, to, actor uuid.UUID) error {
		if err := exp.MergeMember(ctx, tx, tripID, from, to, actor); err != nil {
			return err
		}
		return s.MergeMember(ctx, tx, tripID, from, to, actor)
	}
	return env{t, pool, trips, exp, s}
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

// trip creates a trip with placeholders; returns its id and member id by name (owner = "owner").
func (e env) trip(owner auth.Actor, placeholders ...string) (uuid.UUID, map[string]uuid.UUID) {
	e.t.Helper()
	in := trip.CreateTripInput{ID: uuid.Must(uuid.NewV7()), Title: "Đà Lạt", Description: "Hẹn 7h", Icon: "plane",
		Color: "blue", BaseCurrency: "VND", Timezone: "Asia/Ho_Chi_Minh", Placeholders: placeholders}
	e.t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM settlement.settlement_events WHERE settlement_id IN (SELECT id FROM settlement.settlements WHERE trip_id = $1)`,
			`DELETE FROM settlement.settlements WHERE trip_id = $1`,
			`DELETE FROM expense.expenses WHERE trip_id = $1`,
			`DELETE FROM platform.change_log WHERE trip_id = $1`,
			`DELETE FROM trip.trip_status_history WHERE trip_id = $1`,
			`DELETE FROM trip.join_requests WHERE trip_id = $1`,
			`DELETE FROM trip.trip_join_links WHERE trip_id = $1`,
			`UPDATE trip.trip_members SET merged_into_member_id = NULL WHERE trip_id = $1`,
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
	ids := map[string]uuid.UUID{}
	for _, m := range out.Members {
		name := m.DisplayName
		if m.Role == "owner" {
			name = "owner"
		}
		ids[name] = m.ID
	}
	return in.ID, ids
}

// join adds a real member for a.
func (e env) join(tripID uuid.UUID, a auth.Actor) uuid.UUID {
	e.t.Helper()
	id := uuid.Must(uuid.NewV7())
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO trip.trip_members (id, trip_id, user_id, role) VALUES ($1, $2, $3, 'participant')`,
		id, tripID, a.UserID); err != nil {
		e.t.Fatal(err)
	}
	return id
}

// exact: payer pays amount, split exactly as shares (member → minor amount).
func (e env) exact(a auth.Actor, tripID, payer uuid.UUID, amount int64, shares map[uuid.UUID]int64) {
	e.t.Helper()
	in := expense.CreateExpenseInput{TripID: tripID, ID: uuid.Must(uuid.NewV7()), Kind: "expense", Title: "Chi", Amount: amount,
		Currency: "VND", Category: "food", SpentAt: time.Now(), Payers: []expense.PayerInput{{MemberID: payer.String(), Amount: amount}},
		SplitMethod: expense.SplitExact}
	for m, v := range shares {
		in.Splits = append(in.Splits, expense.SplitInput{MemberID: m.String(), InputValue: strconv.FormatInt(v, 10)})
	}
	if _, _, err := e.exp.CreateExpense(context.Background(), a, in); err != nil {
		e.t.Fatal(err)
	}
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

func (e env) status(tripID uuid.UUID) string {
	var s string
	e.pool.QueryRow(context.Background(), `SELECT status FROM trip.trips WHERE id = $1`, tripID).Scan(&s)
	return s
}

func (e env) plan(a auth.Actor, tripID uuid.UUID) []Settlement {
	e.t.Helper()
	p, err := e.s.GetPlan(context.Background(), a, GetPlanInput{TripID: tripID})
	if err != nil {
		e.t.Fatal(err)
	}
	return p.Items
}

// AC-SET-01…06 and FR-SET-11/12/15: balances → end → plan → mark paid → settled → reopen.
func TestSettlementLifecycle(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	minh, trang := e.user("Minh"), e.user("Trang")
	tripID, m := e.trip(minh, "Lan", "Huy")
	m["Trang"] = e.join(tripID, trang)

	// Data Contracts §6.4.3: Minh +2.500.000, Lan −600.000, Huy −600.000, Trang −1.300.000.
	e.exact(minh, tripID, m["owner"], 2500000, map[uuid.UUID]int64{m["Lan"]: 600000, m["Huy"]: 600000, m["Trang"]: 1300000})

	b, err := e.s.GetBalances(ctx, trang, TripRef{tripID})
	if err != nil || b.Currency != "VND" || len(b.Items) != 4 {
		t.Fatalf("balances: %+v %v", b, err)
	}
	for _, it := range b.Items {
		want := map[uuid.UUID]int64{m["owner"]: 2500000, m["Lan"]: -600000, m["Huy"]: -600000, m["Trang"]: -1300000}[it.MemberID]
		if it.Balance != want || it.Paid-it.Share+it.SettledNet != it.Balance {
			t.Errorf("balance %v = %+v, want %d", it.MemberID, it.BalanceTotals, want)
		}
	}

	prev, err := e.s.GetPlan(ctx, minh, GetPlanInput{TripID: tripID, Preview: true})
	if err != nil || !prev.Provisional || len(prev.Preview) != 3 || len(prev.Items) != 0 || prev.Preview[0].Amount != 1300000 {
		t.Fatalf("preview: %+v %v", prev, err)
	}

	// Removing a member with a balance is refused (FR-MEM-06).
	err = e.trips.RemoveMember(ctx, minh, trip.MemberRef{TripID: tripID, MemberID: m["Lan"]})
	if ae, ok := apperr.As(err); !ok || ae.Code != apperr.MemberHasBalance || ae.Details["balance_minor"] != int64(-600000) {
		t.Fatalf("remove Lan: %v", err)
	}

	tr, err := e.trips.EndTrip(ctx, minh, trip.TripRef{TripID: tripID})
	if err != nil || tr.Status != "settling" {
		t.Fatalf("end: %+v %v", tr, err)
	}
	plan := e.plan(trang, tripID)
	if len(plan) != 3 || plan[0].FromMemberID != m["Trang"] || plan[0].Amount != 1300000 || plan[0].PlanRound != 1 {
		t.Fatalf("AC-SET-01 plan: %+v", plan)
	}
	byFrom := map[uuid.UUID]Settlement{}
	for _, p := range plan {
		byFrom[p.FromMemberID] = p
	}

	// AC-SET-05: Minh is not Trang's payer (Trang is a real member) → 403. The Owner may act for a placeholder.
	if _, err := e.s.MarkPaid(ctx, minh, SettlementRef{byFrom[m["Trang"]].ID}); code(err) != apperr.ForbiddenRole {
		t.Fatalf("AC-SET-05: %v", err)
	}
	if st, err := e.s.MarkPaid(ctx, trang, SettlementRef{byFrom[m["Trang"]].ID}); err != nil || st.Status != "paid" || st.PaidAt == nil {
		t.Fatalf("AC-SET-02: %+v %v", st, err)
	}
	if _, err := e.s.MarkPaid(ctx, trang, SettlementRef{byFrom[m["Trang"]].ID}); code(err) != apperr.InvalidTransition {
		t.Fatalf("mark twice: %v", err)
	}
	if _, err := e.s.MarkPaid(ctx, minh, SettlementRef{byFrom[m["Huy"]].ID}); err != nil {
		t.Fatalf("owner for placeholder: %v", err)
	}

	// AC-SET-03: reopen cancels pending (Lan), keeps paid; end again plans from the new balances.
	if tr, err := e.trips.ReopenTrip(ctx, minh, trip.TripRef{TripID: tripID}); err != nil || tr.Status != "ongoing" {
		t.Fatalf("reopen: %+v %v", tr, err)
	}
	if p := e.plan(minh, tripID); len(p) != 2 {
		t.Fatalf("after reopen want 2 paid kept, got %+v", p)
	}
	e.exact(minh, tripID, m["owner"], 400000, map[uuid.UUID]int64{m["owner"]: 100000, m["Lan"]: 100000, m["Huy"]: 100000, m["Trang"]: 100000})
	if _, err := e.trips.EndTrip(ctx, minh, trip.TripRef{TripID: tripID}); err != nil {
		t.Fatal(err)
	}
	var round2 []Settlement
	for _, p := range e.plan(minh, tripID) {
		if p.PlanRound == 2 {
			round2 = append(round2, p)
		}
	}
	// Lan 600k + 100k, Huy 100k, Trang 100k → three transfers to Minh.
	if len(round2) != 3 || round2[0].Amount != 700000 {
		t.Fatalf("round 2: %+v", round2)
	}
	for i, p := range round2 {
		actor := minh
		if p.FromMemberID == m["Trang"] {
			actor = trang
		}
		if _, err := e.s.MarkPaid(ctx, actor, SettlementRef{p.ID}); err != nil {
			t.Fatal(err)
		}
		if want := map[bool]string{true: "settled", false: "settling"}[i == len(round2)-1]; e.status(tripID) != want {
			t.Fatalf("AC-SET-04 after %d paid: %s", i+1, e.status(tripID))
		}
	}
	if b, _ := e.s.GetBalances(ctx, minh, TripRef{tripID}); b.Items[0].Balance != 0 {
		t.Fatalf("balances after settle: %+v", b)
	}

	// AC-SET-06: settled → settling keeps the plan; unmark + mark settles again.
	before := len(e.plan(minh, tripID))
	if tr, err := e.trips.ReopenTrip(ctx, minh, trip.TripRef{TripID: tripID}); err != nil || tr.Status != "settling" {
		t.Fatalf("reopen settled: %+v %v", tr, err)
	}
	if len(e.plan(minh, tripID)) != before || e.status(tripID) != "settling" {
		t.Fatal("plan changed on settled → settling")
	}
	if st, err := e.s.UnmarkPaid(ctx, minh, SettlementRef{round2[0].ID}); err != nil || st.Status != "pending" {
		t.Fatalf("unmark: %+v %v", st, err)
	}
	if _, err := e.s.MarkPaid(ctx, minh, SettlementRef{round2[0].ID}); err != nil || e.status(tripID) != "settled" {
		t.Fatalf("re-mark: %v %s", err, e.status(tripID))
	}
	if _, err := e.s.UnmarkPaid(ctx, minh, SettlementRef{round2[0].ID}); code(err) != apperr.InvalidTransition {
		t.Fatalf("unmark when settled: %v", err)
	}
	if _, err := e.trips.EndTrip(ctx, minh, trip.TripRef{TripID: tripID}); code(err) != apperr.InvalidTransition {
		t.Fatalf("end when settled: %v", err)
	}

	bd, err := e.s.GetBalanceBreakdown(ctx, trang, MemberRef{tripID, m["Trang"]})
	if err != nil || len(bd.Items) != 2 || len(bd.Settlements) != 2 || bd.Totals.Balance != 0 {
		t.Fatalf("breakdown: %+v %v", bd, err)
	}
}

// FR-SET-12: no balance → end goes straight to settled.
func TestEndWithoutBalances(t *testing.T) {
	e := setup(t)
	minh := e.user("Minh")
	tripID, _ := e.trip(minh, "Lan")
	tr, err := e.trips.EndTrip(context.Background(), minh, trip.TripRef{TripID: tripID})
	if err != nil || tr.Status != "settled" {
		t.Fatalf("end: %+v %v", tr, err)
	}
}

// FR-MEM-05 + BR-EXP-03 + BR-SET-04: merging a placeholder moves its expense rows and settlements.
func TestMergePlaceholder(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	minh, lan := e.user("Minh"), e.user("Lan thật")
	tripID, m := e.trip(minh, "Lan")
	real := e.join(tripID, lan)
	e.exact(minh, tripID, m["owner"], 300000, map[uuid.UUID]int64{m["Lan"]: 200000, real: 100000})

	if err := e.trips.MergePlaceholder(ctx, lan, trip.MergePlaceholderInput{TripID: tripID, MemberID: m["Lan"], UserMemberID: real}); code(err) != apperr.ForbiddenRole {
		t.Fatalf("non-owner merge: %v", err)
	}
	if err := e.trips.MergePlaceholder(ctx, minh, trip.MergePlaceholderInput{TripID: tripID, MemberID: real, UserMemberID: m["Lan"]}); code(err) != apperr.ValidationFailed {
		t.Fatalf("merge real into placeholder: %v", err)
	}
	if err := e.trips.MergePlaceholder(ctx, minh, trip.MergePlaceholderInput{TripID: tripID, MemberID: m["Lan"], UserMemberID: real}); err != nil {
		t.Fatal(err)
	}
	b, err := e.s.GetBalances(ctx, minh, TripRef{tripID})
	if err != nil {
		t.Fatal(err)
	}
	got := map[uuid.UUID]int64{}
	for _, it := range b.Items {
		got[it.MemberID] = it.Balance
	}
	if len(got) != 2 || got[real] != -300000 || got[m["owner"]] != 300000 {
		t.Fatalf("balances after merge: %+v", got)
	}
	var into *uuid.UUID
	e.pool.QueryRow(ctx, `SELECT merged_into_member_id FROM trip.trip_members WHERE id = $1`, m["Lan"]).Scan(&into)
	if into == nil || *into != real {
		t.Fatalf("merged_into_member_id = %v", into)
	}
}
