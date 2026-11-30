// Package settlement is the Settlement domain (Domain Requirements §6): balances (Data Contracts §6.4.1),
// the settlement plan (§6.4.2, settle.go) and mark-paid. Implements the trip.MemberRemovalGuard port and the
// trip.trip.status_changed / trip.member.merged handlers. The PDF report is still NOT_IMPLEMENTED.
// Queries are inline pgx until sqlc lands (BACKEND §1).
package settlement

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/expense"
	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/changelog"
	"tripbunch/backend/internal/platform/db"
	"tripbunch/backend/internal/platform/events"
	"tripbunch/backend/internal/trip"
)

type Service struct {
	pool     *pgxpool.Pool
	trips    *trip.Service    // AssertCan, members, PlanAllPaid
	expenses *expense.Service // ledger
}

func NewService(pool *pgxpool.Pool, trips *trip.Service, expenses *expense.Service) *Service {
	return &Service{pool: pool, trips: trips, expenses: expenses}
}

// Response types (openapi schemas).
type (
	Balances struct {
		Currency string          `json:"currency"`
		Items    []MemberBalance `json:"items"`
	}
	// BalanceTotals: balance = paid − share + settled_net; > 0 gets money back, < 0 owes.
	BalanceTotals struct {
		Paid       int64 `json:"paid"`
		Share      int64 `json:"share"`
		SettledNet int64 `json:"settled_net"`
		Balance    int64 `json:"balance"`
	}
	MemberBalance struct {
		MemberID uuid.UUID `json:"member_id"`
		BalanceTotals
	}
	BalanceBreakdown struct {
		MemberID    uuid.UUID               `json:"member_id"`
		Currency    string                  `json:"currency"`
		Items       []expense.MemberExpense `json:"items"`
		Settlements []Settlement            `json:"settlements"`
		Totals      BalanceTotals           `json:"totals"`
	}
	SettlementPlan struct {
		Currency    string       `json:"currency"`
		Provisional bool         `json:"provisional"`
		Items       []Settlement `json:"items"`
		Preview     []Transfer   `json:"preview"`
	}
	Settlement struct {
		ID           uuid.UUID  `json:"id"`
		TripID       uuid.UUID  `json:"trip_id"`
		PlanRound    int        `json:"plan_round"`
		FromMemberID uuid.UUID  `json:"from_member_id"`
		ToMemberID   uuid.UUID  `json:"to_member_id"`
		Amount       int64      `json:"amount"`
		Status       string     `json:"status"`
		PaidAt       *time.Time `json:"paid_at"`
		CancelledAt  *time.Time `json:"cancelled_at"`
		Version      int        `json:"version"`
	}
	ReportJob    struct{} // 202 body { job_id }
	ReportStatus struct{}
)

// Path-only inputs.
type (
	TripRef       struct{ TripID uuid.UUID }
	MemberRef     struct{ TripID, MemberID uuid.UUID }
	SettlementRef struct{ SettlementID uuid.UUID }
	ReportRef     struct{ JobID uuid.UUID }
)

// GetPlanInput: TripID + ?preview.
type GetPlanInput struct {
	TripID  uuid.UUID
	Preview bool
}

// ── Reads ──

// GetBalances: every member with an expense or a settlement, left members included (FR-SET-01/02), in trip
// member order (Owner first).
func (s *Service) GetBalances(ctx context.Context, actor auth.Actor, in TripRef) (Balances, error) {
	out := Balances{Items: []MemberBalance{}}
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.trips.AssertAccess(ctx, tx, actor, in.TripID, "trip.view")
		if err != nil {
			return err
		}
		out.Currency = a.BaseCurrency
		totals, err := s.totals(ctx, tx, in.TripID)
		if err != nil {
			return err
		}
		ms, err := s.trips.SyncMembers(ctx, tx, in.TripID, nil)
		if err != nil {
			return err
		}
		for _, m := range ms {
			if t, ok := totals[m.ID]; ok {
				out.Items = append(out.Items, MemberBalance{m.ID, t})
			}
		}
		return nil
	})
	return out, err
}

// GetBalanceBreakdown explains one member's balance (FR-SET-03, SCR-014).
func (s *Service) GetBalanceBreakdown(ctx context.Context, actor auth.Actor, in MemberRef) (BalanceBreakdown, error) {
	out := BalanceBreakdown{MemberID: in.MemberID}
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.trips.AssertAccess(ctx, tx, actor, in.TripID, "trip.view")
		if err != nil {
			return err
		}
		if ms, err := s.trips.SyncMembers(ctx, tx, in.TripID, []uuid.UUID{in.MemberID}); err != nil {
			return err
		} else if len(ms) == 0 {
			return apperr.New(apperr.NotFound, "member not found")
		}
		out.Currency = a.BaseCurrency
		if out.Items, err = s.expenses.MemberExpenses(ctx, tx, in.TripID, in.MemberID); err != nil {
			return err
		}
		if out.Settlements, err = load(ctx, tx, `trip_id = $1 AND status = 'paid' AND $2 IN (from_member_id, to_member_id)`,
			in.TripID, in.MemberID); err != nil {
			return err
		}
		totals, err := s.totals(ctx, tx, in.TripID)
		out.Totals = totals[in.MemberID]
		return err
	})
	return out, err
}

// GetPlan: preview=true while planning / ongoing → the provisional plan, not stored (FR-SET-04); otherwise the
// stored settlements of every round, cancelled ones left out (paid ones of earlier rounds still count, FR-SET-11).
func (s *Service) GetPlan(ctx context.Context, actor auth.Actor, in GetPlanInput) (SettlementPlan, error) {
	out := SettlementPlan{Items: []Settlement{}, Preview: []Transfer{}}
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.trips.AssertAccess(ctx, tx, actor, in.TripID, "trip.view")
		if err != nil {
			return err
		}
		out.Currency = a.BaseCurrency
		if in.Preview && (a.Status == "planning" || a.Status == "ongoing") {
			out.Provisional = true
			out.Preview, err = s.plan(ctx, tx, in.TripID)
			return err
		}
		out.Items, err = load(ctx, tx, `trip_id = $1 AND status <> 'cancelled'`, in.TripID)
		return err
	})
	return out, err
}

// ── Mark paid ──

// MarkPaid: the payer (Owner for a placeholder payer) marks pending → paid while the trip is settling
// (FR-SET-20/23, BR-SET-01/02). The last one paid settles the trip in the same transaction (FR-SET-26).
func (s *Service) MarkPaid(ctx context.Context, actor auth.Actor, in SettlementRef) (Settlement, error) {
	return s.mark(ctx, actor, in.SettlementID, "pending", "paid")
}

// UnmarkPaid: the payer undoes paid → pending while the trip is settling (FR-SET-22).
func (s *Service) UnmarkPaid(ctx context.Context, actor auth.Actor, in SettlementRef) (Settlement, error) {
	return s.mark(ctx, actor, in.SettlementID, "paid", "pending")
}

var errNotFound = apperr.New(apperr.NotFound, "settlement not found")

func (s *Service) mark(ctx context.Context, actor auth.Actor, id uuid.UUID, from, to string) (Settlement, error) {
	var out Settlement
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var tripID uuid.UUID
		err := tx.QueryRow(ctx, `SELECT trip_id FROM settlement.settlements WHERE id = $1`, id).Scan(&tripID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound
		}
		if err != nil {
			return err
		}
		a, err := s.trips.AssertAccess(ctx, tx, actor, tripID, "settlement.mark_paid") // locks the trip row first
		if err != nil {
			return err
		}
		ss, err := lockRows(ctx, tx, `id = $1`, id)
		if err != nil {
			return err
		}
		cur := ss[0]
		if err := s.checkPayer(ctx, tx, a, tripID, cur.FromMemberID); err != nil {
			return err
		}
		if a.Status != "settling" || cur.Status != from {
			return apperr.New(apperr.InvalidTransition, "settlement is "+cur.Status+", trip is "+a.Status)
		}
		paidAt := "NULL"
		if to == "paid" {
			paidAt = "now()"
		}
		if out, err = setStatus(ctx, tx, cur, to, `paid_at = `+paidAt, &a.MemberID); err != nil {
			return err
		}
		if to == "paid" {
			var open bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM settlement.settlements
				WHERE trip_id = $1 AND status = 'pending')`, tripID).Scan(&open); err != nil {
				return err
			}
			if !open {
				if err := publish(ctx, tx, tripID, "settlement.plan.all_paid", nil, tripID, nil); err != nil {
					return err
				}
				return s.trips.PlanAllPaid(ctx, tx, tripID)
			}
		}
		return nil
	})
	return out, err
}

// checkPayer: only from_member, or the Owner when from_member is a placeholder (BR-SET-01, AC-SET-05).
func (s *Service) checkPayer(ctx context.Context, tx pgx.Tx, a trip.Access, tripID, from uuid.UUID) error {
	if a.MemberID == from {
		return nil
	}
	if a.Role == "owner" {
		ms, err := s.trips.SyncMembers(ctx, tx, tripID, []uuid.UUID{from})
		if err != nil {
			return err
		}
		if len(ms) == 1 && ms[0].IsPlaceholder {
			return nil
		}
	}
	return apperr.New(apperr.ForbiddenRole, "only the payer marks this settlement")
}

// ── Handlers of Trip events (synchronous, caller's transaction) ──

// StatusChanged handles trip.trip.status_changed (BACKEND_CONTRACTS §2.7):
//   - planning | ongoing → settling: freeze the plan from the current balances as a new round of pending
//     settlements (FR-SET-10); no transfer needed → allPaid (FR-SET-12);
//   - settling → ongoing: pending settlements cancelled, paid kept (FR-SET-11);
//   - settled → settling: nothing, the plan stays (FR-SET-15).
func (s *Service) StatusChanged(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, from, to string) (bool, error) {
	switch {
	case to == "settling" && (from == "planning" || from == "ongoing"):
		plan, err := s.plan(ctx, tx, tripID)
		if err != nil {
			return false, err
		}
		if len(plan) == 0 {
			return true, publish(ctx, tx, tripID, "settlement.plan.all_paid", nil, tripID, nil)
		}
		var round int
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(plan_round), 0) + 1 FROM settlement.settlements WHERE trip_id = $1`,
			tripID).Scan(&round); err != nil {
			return false, err
		}
		for _, p := range plan {
			id := uuid.Must(uuid.NewV7())
			if _, err := tx.Exec(ctx, `INSERT INTO settlement.settlements (id, trip_id, plan_round, from_member_id, to_member_id, amount)
				VALUES ($1, $2, $3, $4, $5, $6)`, id, tripID, round, p.FromMemberID, p.ToMemberID, p.Amount); err != nil {
				return false, err
			}
			if err := changelog.Append(ctx, tx, tripID, "settlements", id, "upsert", ptr(1)); err != nil {
				return false, err
			}
		}
		return false, publish(ctx, tx, tripID, "settlement.plan.created", nil, tripID, map[string]any{"plan_round": round, "count": len(plan)})
	case from == "settling" && to == "ongoing":
		ss, err := lockRows(ctx, tx, `trip_id = $1 AND status = 'pending'`, tripID)
		if err != nil {
			return false, err
		}
		for _, cur := range ss {
			if _, err := setStatus(ctx, tx, cur, "cancelled", `cancelled_at = now()`, nil); err != nil {
				return false, err
			}
		}
	}
	return false, nil
}

// MergeMember handles trip.member.merged {from, to} (BR-SET-04): settlements of from move to to; one that would
// become to paying to is cancelled instead (its effect on balances is 0 either way).
func (s *Service) MergeMember(ctx context.Context, tx pgx.Tx, tripID, from, to, actor uuid.UUID) error {
	ss, err := lockRows(ctx, tx, `trip_id = $1 AND status <> 'cancelled' AND $2 IN (from_member_id, to_member_id)`, tripID, from)
	if err != nil {
		return err
	}
	for _, cur := range ss {
		if cur.FromMemberID == to || cur.ToMemberID == to {
			if _, err := setStatus(ctx, tx, cur, "cancelled", `cancelled_at = now()`, &actor); err != nil {
				return err
			}
			continue
		}
		var version int
		if err := tx.QueryRow(ctx, `UPDATE settlement.settlements SET
				from_member_id = CASE WHEN from_member_id = $2 THEN $3 ELSE from_member_id END,
				to_member_id = CASE WHEN to_member_id = $2 THEN $3 ELSE to_member_id END,
				updated_at = now(), version = version + 1
			WHERE id = $1 RETURNING version`, cur.ID, from, to).Scan(&version); err != nil {
			return err
		}
		if err := changelog.Append(ctx, tx, tripID, "settlements", cur.ID, "upsert", &version); err != nil {
			return err
		}
	}
	return nil
}

// CheckMemberRemoval implements trip.MemberRemovalGuard (FR-MEM-06): balance ≠ 0 → 409 MEMBER_HAS_BALANCE
// with MemberHasBalanceDetails.
func (s *Service) CheckMemberRemoval(ctx context.Context, tx pgx.Tx, tripID, memberID uuid.UUID) error {
	totals, err := s.totals(ctx, tx, tripID)
	if err != nil {
		return err
	}
	b := totals[memberID].Balance
	if b == 0 {
		return nil
	}
	ms, err := s.trips.SyncMembers(ctx, tx, tripID, []uuid.UUID{memberID})
	if err != nil {
		return err
	}
	currency, err := s.trips.TripCurrency(ctx, tx, tripID)
	if err != nil {
		return err
	}
	details := map[string]any{"member_id": memberID, "balance_minor": b, "currency": currency}
	if len(ms) == 1 {
		details["display_name"] = ms[0].DisplayName
	}
	return &apperr.Error{Code: apperr.MemberHasBalance, Message: "member still has a balance", Details: details}
}

// SyncSettlements is the read-only view for delta pull / realtime: ids nil = every settlement of the trip.
func (s *Service) SyncSettlements(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, ids []uuid.UUID) ([]Settlement, error) {
	if ids == nil {
		return load(ctx, tx, `trip_id = $1`, tripID)
	}
	return load(ctx, tx, `trip_id = $1 AND id = ANY($2)`, tripID, ids)
}

// RequestReport inserts River job trip_report (BACKEND §9).
func (s *Service) RequestReport(ctx context.Context, actor auth.Actor, in TripRef) (ReportJob, error) {
	return ReportJob{}, apperr.NotImplementedYet("settlement.RequestReport")
}

// GetReport reads the job state from river_job (BACKEND §9).
func (s *Service) GetReport(ctx context.Context, actor auth.Actor, in ReportRef) (ReportStatus, error) {
	return ReportStatus{}, apperr.NotImplementedYet("settlement.GetReport")
}

// ── helpers ──

// totals: paid / share from Expense, settled_net from paid settlements (Data Contracts §6.4.1), per member with
// an expense or a non-cancelled settlement.
func (s *Service) totals(ctx context.Context, tx pgx.Tx, tripID uuid.UUID) (map[uuid.UUID]BalanceTotals, error) {
	es, err := s.expenses.MemberTotals(ctx, tx, tripID)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]BalanceTotals, len(es))
	for id, e := range es {
		out[id] = BalanceTotals{Paid: e.Paid, Share: e.Share}
	}
	ss, err := load(ctx, tx, `trip_id = $1 AND status <> 'cancelled'`, tripID)
	if err != nil {
		return nil, err
	}
	for _, st := range ss {
		f, t := out[st.FromMemberID], out[st.ToMemberID]
		if st.Status == "paid" {
			f.SettledNet += st.Amount
			t.SettledNet -= st.Amount
		}
		out[st.FromMemberID], out[st.ToMemberID] = f, t
	}
	for id, b := range out {
		b.Balance = b.Paid - b.Share + b.SettledNet
		out[id] = b
	}
	return out, nil
}

// plan runs the deterministic greedy (settle.go) on the current balances.
func (s *Service) plan(ctx context.Context, tx pgx.Tx, tripID uuid.UUID) ([]Transfer, error) {
	totals, err := s.totals(ctx, tx, tripID)
	if err != nil {
		return nil, err
	}
	balances := make(map[string]int64, len(totals))
	for id, b := range totals {
		balances[id.String()] = b.Balance
	}
	return Minimize(balances)
}

const cols = `id, trip_id, plan_round, from_member_id, to_member_id, amount, status, paid_at, cancelled_at, version`

func load(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]Settlement, error) {
	return query(ctx, tx, where, "", args)
}

func lockRows(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]Settlement, error) {
	return query(ctx, tx, where, " FOR UPDATE", args)
}

func query(ctx context.Context, tx pgx.Tx, where, lock string, args []any) ([]Settlement, error) {
	rows, _ := tx.Query(ctx, `SELECT `+cols+` FROM settlement.settlements WHERE `+where+
		` ORDER BY plan_round, created_at, id`+lock, args...)
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Settlement, error) {
		var x Settlement
		return x, r.Scan(&x.ID, &x.TripID, &x.PlanRound, &x.FromMemberID, &x.ToMemberID, &x.Amount, &x.Status,
			&x.PaidAt, &x.CancelledAt, &x.Version)
	})
	if out == nil {
		out = []Settlement{}
	}
	return out, err
}

// setStatus moves one settlement to status (plus extra SET), writes its event and change_log row.
func setStatus(ctx context.Context, tx pgx.Tx, cur Settlement, status, set string, actor *uuid.UUID) (Settlement, error) {
	var out Settlement
	if err := tx.QueryRow(ctx, `UPDATE settlement.settlements SET status = $2, `+set+`, updated_at = now(), version = version + 1
		WHERE id = $1 RETURNING `+cols, cur.ID, status).Scan(&out.ID, &out.TripID, &out.PlanRound, &out.FromMemberID,
		&out.ToMemberID, &out.Amount, &out.Status, &out.PaidAt, &out.CancelledAt, &out.Version); err != nil {
		return Settlement{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO settlement.settlement_events (settlement_id, from_status, to_status, actor_member_id)
		VALUES ($1, $2, $3, $4)`, cur.ID, cur.Status, status, actor); err != nil {
		return Settlement{}, err
	}
	if typ := map[string]string{"paid": "settlement.settlement.paid", "pending": "settlement.settlement.unpaid"}[status]; typ != "" {
		if err := publish(ctx, tx, cur.TripID, typ, actor, cur.ID, map[string]any{
			"from_member_id": cur.FromMemberID, "to_member_id": cur.ToMemberID, "amount": cur.Amount}); err != nil {
			return Settlement{}, err
		}
	}
	return out, changelog.Append(ctx, tx, cur.TripID, "settlements", cur.ID, "upsert", &out.Version)
}

func ptr[T any](v T) *T { return &v }

func publish(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, typ string, actor *uuid.UUID, entity uuid.UUID, data map[string]any) error {
	return events.Publish(ctx, tx, events.Event{Type: typ, TripID: tripID, ActorMemberID: actor, EntityID: entity, Data: data})
}
