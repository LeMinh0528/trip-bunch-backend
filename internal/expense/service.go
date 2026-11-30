// Package expense is the Expense domain (Domain Requirements §5): expenses and transfers, splits (split.go),
// revisions, summary and stats (stats.go), the ledger Settlement reads, and the trip.BaseCurrencyGuard port.
// Queries are inline pgx until sqlc lands (BACKEND §1).
package expense

import (
	"context"
	"encoding/json"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/changelog"
	"tripbunch/backend/internal/platform/db"
	"tripbunch/backend/internal/platform/events"
	"tripbunch/backend/internal/trip"
)

type Service struct {
	pool  *pgxpool.Pool
	trips *trip.Service // AssertCan, members, trips of a user

	// TripDays returns a trip's day dates (YYYY-MM-DD) for GET /me/stats (FR-TRIP-17). Set by cmd/server to
	// Itinerary: a func, not an import, because Expense and Itinerary both sit under Trip (BACKEND §2.2).
	// nil → days come from the trip's start/end dates.
	TripDays func(ctx context.Context, tx pgx.Tx, tripID uuid.UUID) ([]string, error)
}

func NewService(pool *pgxpool.Pool, trips *trip.Service) *Service {
	return &Service{pool: pool, trips: trips}
}

// LedgerEntry is one member's balance change in base currency (Σ payers − Σ splits of live expenses,
// expense.expense_ledger). Σ Delta per trip = 0 (INV-EXP-4). Settlement reads it through GetLedger.
type LedgerEntry struct {
	MemberID string
	Delta    int64
}

// Response types (openapi schemas). Payer, SplitResult (= SplitPreview) are in split.go.
type (
	Expense struct {
		ID                uuid.UUID      `json:"id"`
		TripID            uuid.UUID      `json:"trip_id"`
		Kind              string         `json:"kind"`
		Title             string         `json:"title"`
		Amount            int64          `json:"amount"`
		Currency          string         `json:"currency"`
		FxRate            string         `json:"fx_rate"`
		FxSource          *string        `json:"fx_source"`
		AmountBase        int64          `json:"amount_base"`
		Category          string         `json:"category"`
		SpentAt           time.Time      `json:"spent_at"`
		SplitMethod       string         `json:"split_method"`
		Payers            []Payer        `json:"payers"`
		Splits            []ExpenseSplit `json:"splits"`
		Note              *string        `json:"note"`
		CreatedByMemberID uuid.UUID      `json:"created_by_member_id"`
		CreatedAt         time.Time      `json:"created_at"`
		UpdatedAt         time.Time      `json:"updated_at"`
		DeletedAt         *time.Time     `json:"deleted_at"`
		Version           int            `json:"version"`
	}
	// ExpenseSplit is openapi Split (with the stored input_value).
	ExpenseSplit struct {
		MemberID   string  `json:"member_id"`
		InputValue *string `json:"input_value"`
		Amount     int64   `json:"amount"`
		AmountBase int64   `json:"amount_base"`
	}
	ExpensePage struct {
		Items      []Expense `json:"items"`
		NextCursor *string   `json:"next_cursor"`
	}
	ExpenseRevision struct {
		Version       int             `json:"version"`
		ActorMemberID uuid.UUID       `json:"actor_member_id"`
		Snapshot      json.RawMessage `json:"snapshot"`
		CreatedAt     time.Time       `json:"created_at"`
	}
	RevisionList struct {
		Items []ExpenseRevision `json:"items"`
	}
)

// Path-only inputs.
type (
	TripRef    struct{ TripID uuid.UUID }
	ExpenseRef struct{ ExpenseID uuid.UUID }
)

// Inputs (openapi request of the same operation). ClientAt (X-Client-At) is only for History (FR-HIS-07),
// which has no writer yet.
type (
	ListExpensesInput struct {
		TripID     uuid.UUID
		Category   string
		Payer      *uuid.UUID
		InvolvesMe bool
		Cursor     string
		Limit      int
	}
	CreateExpenseInput struct { // ExpenseCreate
		TripID      uuid.UUID    `json:"-"`
		ClientAt    *time.Time   `json:"-"`
		ID          uuid.UUID    `json:"id"`
		Kind        string       `json:"kind"`
		Title       string       `json:"title"`
		Amount      int64        `json:"amount"`
		Currency    string       `json:"currency"`
		FxRate      *string      `json:"fx_rate"`
		FxSource    *string      `json:"fx_source"`
		Category    string       `json:"category"`
		SpentAt     time.Time    `json:"spent_at"`
		Payers      []PayerInput `json:"payers"`
		SplitMethod string       `json:"split_method"`
		Splits      []SplitInput `json:"splits"`
		Note        *string      `json:"note"`
	}
	UpdateExpenseInput struct { // ExpenseUpdate: only the fields to change
		ExpenseID   uuid.UUID        `json:"-"`
		ClientAt    *time.Time       `json:"-"`
		Version     int              `json:"version"`
		Title       *string          `json:"title"`
		Amount      *int64           `json:"amount"`
		Currency    *string          `json:"currency"`
		FxRate      *string          `json:"fx_rate"`
		FxSource    *string          `json:"fx_source"`
		Category    *string          `json:"category"`
		SpentAt     *time.Time       `json:"spent_at"`
		Payers      []PayerInput     `json:"payers"`
		SplitMethod *string          `json:"split_method"`
		Splits      []SplitInput     `json:"splits"`
		Note        trip.Opt[string] `json:"note"`
	}
	DeleteExpenseInput struct {
		ExpenseID uuid.UUID
		Version   int
		ClientAt  *time.Time
	}
)

var (
	categories = []string{"food", "drinks", "coffee", "groceries", "stay", "flight", "coach", "transport", "rental",
		"fuel", "sight", "entertainment", "activity", "tour", "shopping", "gift", "spa", "health", "laundry", "telecom",
		"visa", "insurance", "tips", "fees", "other"}
	fxSources = []string{"trip", "reference", "manual"}

	errExpense = apperr.New(apperr.NotFound, "expense not found")
)

// ── Reads ──

func (s *Service) ListExpenses(ctx context.Context, actor auth.Actor, in ListExpensesInput) (ExpensePage, error) {
	if in.Category != "" && !slices.Contains(categories, in.Category) {
		return ExpensePage{}, apperr.Validation(map[string]string{"category": "unknown value"})
	}
	limit := in.Limit
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 200 {
		return ExpensePage{}, apperr.Validation(map[string]string{"limit": "must be 1-200"})
	}
	offset := 0
	if in.Cursor != "" {
		n, err := strconv.Atoi(in.Cursor)
		if err != nil || n < 0 {
			return ExpensePage{}, apperr.Validation(map[string]string{"cursor": "invalid"})
		}
		offset = n
	}
	out := ExpensePage{Items: []Expense{}}
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		me, err := s.trips.AssertCan(ctx, tx, actor, in.TripID, "trip.view")
		if err != nil {
			return err
		}
		where := `e.trip_id = $1 AND e.deleted_at IS NULL`
		args := []any{in.TripID}
		arg := func(v any) string { args = append(args, v); return "$" + strconv.Itoa(len(args)) }
		if in.Category != "" {
			where += ` AND e.category = ` + arg(in.Category)
		}
		if in.Payer != nil {
			where += ` AND EXISTS (SELECT 1 FROM expense.expense_payers p WHERE p.expense_id = e.id AND p.member_id = ` + arg(*in.Payer) + `)`
		}
		if in.InvolvesMe {
			m := arg(me)
			where += ` AND (EXISTS (SELECT 1 FROM expense.expense_payers p WHERE p.expense_id = e.id AND p.member_id = ` + m + `)
				OR EXISTS (SELECT 1 FROM expense.expense_splits p WHERE p.expense_id = e.id AND p.member_id = ` + m + `))`
		}
		// ponytail: offset cursor like trips; keyset on (spent_at, id) if a trip ever passes a few thousand expenses.
		es, err := load(ctx, tx, where+` ORDER BY e.spent_at DESC, e.id DESC LIMIT `+arg(limit+1)+` OFFSET `+arg(offset), args...)
		if err != nil {
			return err
		}
		if len(es) > limit {
			es = es[:limit]
			out.NextCursor = ptr(strconv.Itoa(offset + limit))
		}
		out.Items = es
		return nil
	})
	return out, err
}

func (s *Service) GetExpense(ctx context.Context, actor auth.Actor, in ExpenseRef) (Expense, error) {
	var out Expense
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		e, err := one(ctx, tx, in.ExpenseID)
		if err != nil {
			return err
		}
		if _, err := s.trips.AssertCan(ctx, tx, actor, e.TripID, "trip.view"); err != nil {
			return err
		}
		if e.DeletedAt != nil {
			return errExpense
		}
		out = e
		return nil
	})
	return out, err
}

// ListRevisions: every version, oldest first (version 1 = the expense as created, FR-EXP-08).
func (s *Service) ListRevisions(ctx context.Context, actor auth.Actor, in ExpenseRef) (RevisionList, error) {
	out := RevisionList{Items: []ExpenseRevision{}}
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		e, err := one(ctx, tx, in.ExpenseID)
		if err != nil {
			return err
		}
		if _, err := s.trips.AssertCan(ctx, tx, actor, e.TripID, "trip.view"); err != nil {
			return err
		}
		rows, _ := tx.Query(ctx, `SELECT version, actor_member_id, snapshot, created_at FROM expense.expense_revisions
			WHERE expense_id = $1 ORDER BY version`, in.ExpenseID)
		out.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (ExpenseRevision, error) {
			var v ExpenseRevision
			return v, r.Scan(&v.Version, &v.ActorMemberID, &v.Snapshot, &v.CreatedAt)
		})
		return err
	})
	return out, err
}

// PreviewSplit runs the split algorithm without writing (same vectors as the apps).
func (s *Service) PreviewSplit(ctx context.Context, actor auth.Actor, in SplitRequest) (SplitResult, error) {
	return ComputeSplit(in)
}

// GetLedger is the internal service Settlement uses for balances (BACKEND_CONTRACTS §5.6), by member_id.
func (s *Service) GetLedger(ctx context.Context, tx pgx.Tx, tripID uuid.UUID) ([]LedgerEntry, error) {
	rows, _ := tx.Query(ctx, `SELECT member_id::text, sum(delta)::bigint FROM expense.expense_ledger
		WHERE trip_id = $1 GROUP BY member_id ORDER BY member_id`, tripID)
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (LedgerEntry, error) {
		var l LedgerEntry
		return l, r.Scan(&l.MemberID, &l.Delta)
	})
}

// SyncExpenses is the read-only view for delta pull / realtime: ids nil = every live expense of the trip;
// with ids, deleted ones too (their change is a delete).
func (s *Service) SyncExpenses(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, ids []uuid.UUID) ([]Expense, error) {
	if ids == nil {
		return load(ctx, tx, `e.trip_id = $1 AND e.deleted_at IS NULL`, tripID)
	}
	return load(ctx, tx, `e.trip_id = $1 AND e.id = ANY($2)`, tripID, ids)
}

// ── Writes ──

// CreateExpense records an expense or transfer (FR-EXP-01, FR-EXP-07). The server recomputes amount_base and
// every share with the split algorithm. Idempotent on the client id (FR-EXP-10): the same id from the same
// member → the stored expense (created = false, 200) when its content matches or it was edited since;
// another content or another trip → 409 VERSION_CONFLICT.
func (s *Service) CreateExpense(ctx context.Context, actor auth.Actor, in CreateExpenseInput) (out Expense, created bool, err error) {
	if in.ID == uuid.Nil {
		return out, false, apperr.Validation(map[string]string{"id": "required"})
	}
	d := draft{Kind: in.Kind, Title: in.Title, Amount: in.Amount, Currency: in.Currency, FxRate: deref(in.FxRate),
		FxSource: in.FxSource, Category: in.Category, SpentAt: in.SpentAt, SplitMethod: in.SplitMethod,
		Payers: in.Payers, Splits: in.Splits, Note: in.Note}
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.trips.AssertAccess(ctx, tx, actor, in.TripID, "expense.create")
		if err != nil {
			return err
		}
		res, err := s.prepare(ctx, tx, in.TripID, a.BaseCurrency, &d, nil)
		if err != nil {
			return err
		}
		existing, err := load(ctx, tx, `e.id = $1`, in.ID)
		if err != nil {
			return err
		}
		if len(existing) == 1 {
			e := existing[0]
			if e.TripID == in.TripID && e.CreatedByMemberID == a.MemberID && e.DeletedAt == nil &&
				(e.Version > 1 || draftOf(e).same(d)) {
				out = e
				return nil
			}
			return apperr.New(apperr.VersionConflict, "a different expense already uses this id")
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO expense.expenses (id, trip_id, kind, title, amount, currency, fx_rate, fx_source, amount_base,
				category, spent_at, split_method, note, created_by_member_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7::numeric, $8, $9, $10, $11, $12, $13, $14)`,
			in.ID, in.TripID, d.Kind, d.Title, d.Amount, d.Currency, d.rate(), d.FxSource, res.AmountBase,
			d.Category, d.SpentAt, d.SplitMethod, d.Note, a.MemberID); err != nil {
			return err
		}
		if err := insertShares(ctx, tx, in.ID, d, res); err != nil {
			return err
		}
		if out, err = s.written(ctx, tx, in.ID, a.MemberID, "upsert"); err != nil {
			return err
		}
		created = true
		return publish(ctx, tx, "expense.expense.created", a.MemberID, in.ClientAt, out, nil)
	})
	return out, created, err
}

// UpdateExpense applies the sent fields (FR-EXP-08): only the creator, or the Owner when the creator is no
// longer an active member; strict version (BR-EXP-01) → 409 VERSION_CONFLICT with details.current. payers and
// splits go together with split_method; amount_base and every share are recomputed, the saved fx_rate stays
// unless a new one is sent (FR-EXP-06). Without new payers an amount change moves to the single payer; with
// several payers it needs new payers (SPLIT_SUM_MISMATCH otherwise).
func (s *Service) UpdateExpense(ctx context.Context, actor auth.Actor, in UpdateExpenseInput) (Expense, error) {
	if in.Version < 1 {
		return Expense{}, apperr.Validation(map[string]string{"version": "required, >= 1"})
	}
	if (in.Payers != nil || in.Splits != nil) && (in.Payers == nil || in.Splits == nil || in.SplitMethod == nil) {
		return Expense{}, apperr.Validation(map[string]string{"payers": "payers, splits and split_method are sent together"})
	}
	var out Expense
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		cur, a, err := s.changeable(ctx, tx, actor, in.ExpenseID)
		if err != nil {
			return err
		}
		if cur.DeletedAt != nil {
			return errExpense
		}
		if cur.Version != in.Version {
			return conflict(cur)
		}
		d := draftOf(cur)
		keep := map[string]bool{}
		for _, p := range d.Payers {
			keep[p.MemberID] = true
		}
		for _, sp := range d.Splits {
			keep[sp.MemberID] = true
		}
		if in.Title != nil {
			d.Title = *in.Title
		}
		if in.Category != nil {
			d.Category = *in.Category
		}
		if in.SpentAt != nil {
			d.SpentAt = *in.SpentAt
		}
		if in.Note.Set {
			d.Note = in.Note.Val
		}
		if in.Currency != nil && *in.Currency != d.Currency {
			d.Currency, d.FxRate, d.FxSource = *in.Currency, "", nil // a new currency needs its own rate
		}
		if in.FxRate != nil {
			d.FxRate, d.FxSource = *in.FxRate, in.FxSource
		}
		if in.Amount != nil && *in.Amount != d.Amount {
			d.Amount = *in.Amount
			if in.Payers == nil && len(d.Payers) == 1 {
				d.Payers[0].Amount = d.Amount
			}
			if in.Splits == nil && d.Kind == "transfer" {
				d.Splits[0].InputValue = ""
			}
		}
		if in.Payers != nil {
			d.Payers, d.Splits, d.SplitMethod = in.Payers, in.Splits, *in.SplitMethod
		}
		res, err := s.prepare(ctx, tx, cur.TripID, a.BaseCurrency, &d, keep)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE expense.expenses SET title = $2, amount = $3, currency = $4, fx_rate = $5::numeric, fx_source = $6,
				amount_base = $7, category = $8, spent_at = $9, split_method = $10, note = $11,
				updated_at = now(), version = version + 1
			WHERE id = $1`, cur.ID, d.Title, d.Amount, d.Currency, d.rate(), d.FxSource, res.AmountBase,
			d.Category, d.SpentAt, d.SplitMethod, d.Note); err != nil {
			return err
		}
		if err := deleteShares(ctx, tx, cur.ID); err != nil {
			return err
		}
		if err := insertShares(ctx, tx, cur.ID, d, res); err != nil {
			return err
		}
		if out, err = s.written(ctx, tx, cur.ID, a.MemberID, "upsert"); err != nil {
			return err
		}
		return publish(ctx, tx, "expense.expense.updated", a.MemberID, in.ClientAt, out, &cur)
	})
	return out, err
}

// DeleteExpense soft-deletes (tombstone for sync, FR-EXP-08): same permission and version rule as update;
// an already deleted expense → done (204, offline replay).
func (s *Service) DeleteExpense(ctx context.Context, actor auth.Actor, in DeleteExpenseInput) error {
	if in.Version < 1 {
		return apperr.Validation(map[string]string{"version": "required, >= 1"})
	}
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		cur, a, err := s.changeable(ctx, tx, actor, in.ExpenseID)
		if err != nil || cur.DeletedAt != nil {
			return err
		}
		if cur.Version != in.Version {
			return conflict(cur)
		}
		if err := publish(ctx, tx, "expense.expense.deleted", a.MemberID, in.ClientAt, cur, nil); err != nil {
			return err
		}
		var version int
		if err := tx.QueryRow(ctx, `UPDATE expense.expenses SET deleted_at = now(), updated_at = now(), version = version + 1
			WHERE id = $1 RETURNING version`, cur.ID).Scan(&version); err != nil {
			return err
		}
		return changelog.Append(ctx, tx, cur.TripID, "expenses", cur.ID, "delete", &version)
	})
}

// MergeMember is Expense's synchronous handler of trip.member.merged {from, to} (BR-EXP-03), in the caller's
// transaction: payers and splits of from move to to; when to already has a row in the same expense the
// amounts (and input_value) add up and the from row goes. Totals per expense do not change (INV-EXP-1/2).
// Each changed expense gets a new version, a revision by actor and a change_log row. Trip's merge-placeholder
// flow (FR-MEM-05) calls it once that flow exists.
func (s *Service) MergeMember(ctx context.Context, tx pgx.Tx, tripID, from, to, actor uuid.UUID) error {
	rows, _ := tx.Query(ctx, `SELECT e.id FROM expense.expenses e WHERE e.trip_id = $1 AND e.deleted_at IS NULL AND (
		EXISTS (SELECT 1 FROM expense.expense_payers p WHERE p.expense_id = e.id AND p.member_id = $2)
		OR EXISTS (SELECT 1 FROM expense.expense_splits p WHERE p.expense_id = e.id AND p.member_id = $2))`, tripID, from)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil || len(ids) == 0 {
		return err
	}
	for _, q := range []string{
		`UPDATE expense.expense_payers t SET amount = t.amount + f.amount, amount_base = t.amount_base + f.amount_base
			FROM expense.expense_payers f WHERE f.expense_id = t.expense_id AND f.member_id = $2 AND t.member_id = $3 AND t.expense_id = ANY($1)`,
		`DELETE FROM expense.expense_payers f USING expense.expense_payers t
			WHERE f.expense_id = t.expense_id AND f.member_id = $2 AND t.member_id = $3 AND f.expense_id = ANY($1)`,
		`UPDATE expense.expense_payers SET member_id = $3 WHERE member_id = $2 AND expense_id = ANY($1)`,
		`UPDATE expense.expense_splits t SET amount = t.amount + f.amount, amount_base = t.amount_base + f.amount_base,
				input_value = t.input_value + f.input_value
			FROM expense.expense_splits f WHERE f.expense_id = t.expense_id AND f.member_id = $2 AND t.member_id = $3 AND t.expense_id = ANY($1)`,
		`DELETE FROM expense.expense_splits f USING expense.expense_splits t
			WHERE f.expense_id = t.expense_id AND f.member_id = $2 AND t.member_id = $3 AND f.expense_id = ANY($1)`,
		`UPDATE expense.expense_splits SET member_id = $3 WHERE member_id = $2 AND expense_id = ANY($1)`,
	} {
		if _, err := tx.Exec(ctx, q, ids, from, to); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE expense.expenses SET updated_at = now(), version = version + 1 WHERE id = ANY($1)`, ids); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := s.written(ctx, tx, id, actor, "upsert"); err != nil {
			return err
		}
	}
	return nil
}

// CheckBaseCurrencyChange implements trip.BaseCurrencyGuard: a trip with expenses keeps its
// base_currency (FR-TRIP-03, AC-TRIP-05).
func (s *Service) CheckBaseCurrencyChange(ctx context.Context, tx pgx.Tx, tripID uuid.UUID) error {
	var has bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM expense.expenses WHERE trip_id = $1 AND deleted_at IS NULL)`, tripID).Scan(&has); err != nil {
		return err
	}
	if has {
		return apperr.Validation(map[string]string{"base_currency": "cannot change once the trip has expenses"})
	}
	return nil
}

// MemberInvolved reports whether the member pays or shares any live expense of the trip (same rows as the
// ledger, so "not involved" means an expense balance of 0).
func (s *Service) MemberInvolved(ctx context.Context, tx pgx.Tx, tripID, memberID uuid.UUID) (bool, error) {
	var yes bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM expense.expenses e
		WHERE e.trip_id = $1 AND e.deleted_at IS NULL AND (
			EXISTS (SELECT 1 FROM expense.expense_payers p WHERE p.expense_id = e.id AND p.member_id = $2)
			OR EXISTS (SELECT 1 FROM expense.expense_splits sp WHERE sp.expense_id = e.id AND sp.member_id = $2)))`,
		tripID, memberID).Scan(&yes)
	return yes, err
}

// ── helpers ──

// changeable loads the expense (deleted ones too) and checks the edit rule of FR-EXP-08 plus the trip lock.
func (s *Service) changeable(ctx context.Context, tx pgx.Tx, actor auth.Actor, id uuid.UUID) (Expense, trip.Access, error) {
	cur, err := one(ctx, tx, id)
	if err != nil {
		return Expense{}, trip.Access{}, err
	}
	a, err := s.trips.AssertAccess(ctx, tx, actor, cur.TripID, "expense.create")
	if err != nil {
		return Expense{}, trip.Access{}, err
	}
	if cur.CreatedByMemberID == a.MemberID {
		return cur, a, nil
	}
	if a.Role == "owner" {
		ms, err := s.trips.SyncMembers(ctx, tx, cur.TripID, []uuid.UUID{cur.CreatedByMemberID})
		if err != nil {
			return Expense{}, trip.Access{}, err
		}
		// ponytail: a creator who deleted their account keeps an active member row (FR-USER-09 is 501), so the
		// Owner cannot take over that case yet; add a user.deleted check when account deletion lands.
		if len(ms) == 1 && (ms[0].LeftAt != nil || ms[0].MergedIntoMemberID != nil) {
			return cur, a, nil
		}
	}
	return Expense{}, trip.Access{}, apperr.New(apperr.ForbiddenRole, "only the person who recorded this expense can change it")
}

// written reloads the expense after a write, stores its revision snapshot and appends the change_log row.
func (s *Service) written(ctx context.Context, tx pgx.Tx, id, actor uuid.UUID, op string) (Expense, error) {
	e, err := one(ctx, tx, id)
	if err != nil {
		return Expense{}, err
	}
	snapshot, err := json.Marshal(e)
	if err != nil {
		return Expense{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO expense.expense_revisions (expense_id, version, actor_member_id, snapshot)
		VALUES ($1, $2, $3, $4)`, id, e.Version, actor, snapshot); err != nil {
		return Expense{}, err
	}
	return e, changelog.Append(ctx, tx, e.TripID, "expenses", id, op, &e.Version)
}

// publish puts an expense.expense.* event on the outbox (History §12.2: title, amount, before → after on update).
func publish(ctx context.Context, tx pgx.Tx, typ string, actor uuid.UUID, at *time.Time, e Expense, before *Expense) error {
	view := func(x Expense) map[string]any {
		return map[string]any{"title": x.Title, "kind": x.Kind, "amount": x.Amount, "currency": x.Currency, "amount_base": x.AmountBase}
	}
	data := view(e)
	if before != nil {
		data["before"] = view(*before)
	}
	return events.Publish(ctx, tx, events.Event{Type: typ, TripID: e.TripID, ActorMemberID: &actor, EntityID: e.ID,
		Data: data, OccurredAt: events.At(at)})
}

func conflict(cur Expense) error {
	return &apperr.Error{Code: apperr.VersionConflict, Message: "expense changed on the server", Details: map[string]any{"current": cur}}
}

const expenseCols = `e.id, e.trip_id, e.kind, e.title, e.amount, e.currency, e.fx_rate::text, e.fx_source, e.amount_base,
	e.category, e.spent_at, e.split_method, e.note, e.created_by_member_id, e.created_at, e.updated_at, e.deleted_at, e.version`

// load returns the expenses matching where (may end with ORDER/LIMIT) with payers and splits, both by member_id.
func load(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]Expense, error) {
	rows, _ := tx.Query(ctx, `SELECT `+expenseCols+` FROM expense.expenses e WHERE `+where, args...)
	es, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Expense, error) {
		var e Expense
		err := r.Scan(&e.ID, &e.TripID, &e.Kind, &e.Title, &e.Amount, &e.Currency, &e.FxRate, &e.FxSource, &e.AmountBase,
			&e.Category, &e.SpentAt, &e.SplitMethod, &e.Note, &e.CreatedByMemberID, &e.CreatedAt, &e.UpdatedAt, &e.DeletedAt, &e.Version)
		e.FxRate = trimDecimal(e.FxRate)
		e.Payers, e.Splits = []Payer{}, []ExpenseSplit{}
		return e, err
	})
	if err != nil || len(es) == 0 {
		return []Expense{}, err
	}
	ids := make([]uuid.UUID, len(es))
	at := make(map[uuid.UUID]int, len(es))
	for i, e := range es {
		ids[i], at[e.ID] = e.ID, i
	}
	rows, _ = tx.Query(ctx, `SELECT expense_id, member_id::text, amount, amount_base FROM expense.expense_payers
		WHERE expense_id = ANY($1) ORDER BY expense_id, member_id`, ids)
	var eid uuid.UUID
	var p Payer
	if _, err := pgx.ForEachRow(rows, []any{&eid, &p.MemberID, &p.Amount, &p.AmountBase}, func() error {
		es[at[eid]].Payers = append(es[at[eid]].Payers, p)
		return nil
	}); err != nil {
		return nil, err
	}
	rows, _ = tx.Query(ctx, `SELECT expense_id, member_id::text, input_value::text, amount, amount_base FROM expense.expense_splits
		WHERE expense_id = ANY($1) ORDER BY expense_id, member_id`, ids)
	var sp ExpenseSplit
	_, err = pgx.ForEachRow(rows, []any{&eid, &sp.MemberID, &sp.InputValue, &sp.Amount, &sp.AmountBase}, func() error {
		if sp.InputValue != nil {
			sp.InputValue = ptr(trimDecimal(*sp.InputValue))
		}
		es[at[eid]].Splits = append(es[at[eid]].Splits, sp)
		return nil
	})
	return es, err
}

func one(ctx context.Context, tx pgx.Tx, id uuid.UUID) (Expense, error) {
	es, err := load(ctx, tx, `e.id = $1`, id)
	if err != nil {
		return Expense{}, err
	}
	if len(es) == 0 {
		return Expense{}, errExpense
	}
	return es[0], nil
}

func deleteShares(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	for _, q := range []string{`DELETE FROM expense.expense_payers WHERE expense_id = $1`, `DELETE FROM expense.expense_splits WHERE expense_id = $1`} {
		if _, err := tx.Exec(ctx, q, id); err != nil {
			return err
		}
	}
	return nil
}

// insertShares writes payers and splits from the computed result; input_value is kept as sent (null for equal).
func insertShares(ctx context.Context, tx pgx.Tx, id uuid.UUID, d draft, res SplitResult) error {
	for _, p := range res.Payers {
		if _, err := tx.Exec(ctx, `INSERT INTO expense.expense_payers (expense_id, member_id, amount, amount_base) VALUES ($1, $2, $3, $4)`,
			id, p.MemberID, p.Amount, p.AmountBase); err != nil {
			return err
		}
	}
	inputs := map[string]string{}
	for _, sp := range d.Splits {
		inputs[sp.MemberID] = sp.InputValue
	}
	for _, sp := range res.Splits {
		var input *string
		if d.SplitMethod != SplitEqual {
			input = ptr(inputs[sp.MemberID])
		}
		if _, err := tx.Exec(ctx, `INSERT INTO expense.expense_splits (expense_id, member_id, input_value, amount, amount_base)
			VALUES ($1, $2, $3::numeric, $4, $5)`, id, sp.MemberID, input, sp.Amount, sp.AmountBase); err != nil {
			return err
		}
	}
	return nil
}

// draft is an expense being written, before the split is computed.
type draft struct {
	Kind, Title string
	Amount      int64
	Currency    string
	FxRate      string // "" = same as base currency (stored 1)
	FxSource    *string
	Category    string
	SpentAt     time.Time
	SplitMethod string
	Payers      []PayerInput
	Splits      []SplitInput
	Note        *string
}

func (d draft) rate() string {
	if d.FxRate == "" {
		return "1"
	}
	return d.FxRate
}

func draftOf(e Expense) draft {
	d := draft{Kind: e.Kind, Title: e.Title, Amount: e.Amount, Currency: e.Currency, FxSource: e.FxSource,
		Category: e.Category, SpentAt: e.SpentAt, SplitMethod: e.SplitMethod, Note: e.Note}
	if e.FxSource != nil {
		d.FxRate = e.FxRate
	}
	for _, p := range e.Payers {
		d.Payers = append(d.Payers, PayerInput{MemberID: p.MemberID, Amount: p.Amount})
	}
	for _, sp := range e.Splits {
		d.Splits = append(d.Splits, SplitInput{MemberID: sp.MemberID, InputValue: deref(sp.InputValue)})
	}
	return d
}

// same compares two normalized drafts (decimals by value, member lists by member).
func (d draft) same(o draft) bool {
	if d.Kind != o.Kind || d.Title != o.Title || d.Amount != o.Amount || d.Currency != o.Currency ||
		!sameDecimal(d.FxRate, o.FxRate) || deref(d.FxSource) != deref(o.FxSource) || d.Category != o.Category ||
		!d.SpentAt.Equal(o.SpentAt) || d.SplitMethod != o.SplitMethod || deref(d.Note) != deref(o.Note) ||
		len(d.Payers) != len(o.Payers) || len(d.Splits) != len(o.Splits) {
		return false
	}
	payers := map[string]int64{}
	for _, p := range d.Payers {
		payers[p.MemberID] = p.Amount
	}
	for _, p := range o.Payers {
		if a, ok := payers[p.MemberID]; !ok || a != p.Amount {
			return false
		}
	}
	splits := map[string]string{}
	for _, sp := range d.Splits {
		splits[sp.MemberID] = sp.InputValue
	}
	for _, sp := range o.Splits {
		v, ok := splits[sp.MemberID]
		if !ok || (d.SplitMethod != SplitEqual && !sameDecimal(v, sp.InputValue)) {
			return false
		}
	}
	return true
}

// prepare validates and normalizes d for a trip with base currency, checks its members (active ones, or
// already on the expense when keep says so, BR-EXP-02) and computes the split.
func (s *Service) prepare(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, base string, d *draft, keep map[string]bool) (SplitResult, error) {
	f := map[string]string{}
	if d.Kind != "expense" && d.Kind != "transfer" {
		f["kind"] = "must be expense or transfer"
	}
	d.Title = strings.TrimSpace(d.Title)
	if n := utf8.RuneCountInString(d.Title); n == 0 || n > 100 {
		f["title"] = "must be 1-100 characters"
	}
	if !slices.Contains(categories, d.Category) {
		f["category"] = "unknown value"
	}
	if d.SpentAt.IsZero() {
		f["spent_at"] = "required"
	}
	if d.Note != nil {
		if t := strings.TrimSpace(*d.Note); t == "" {
			d.Note = nil
		} else if utf8.RuneCountInString(t) > 2000 {
			f["note"] = "must be at most 2000 characters"
		} else {
			d.Note = &t
		}
	}
	if d.Currency == base {
		if d.FxRate != "" && !sameDecimal(d.FxRate, "1") {
			f["fx_rate"] = "must be empty or 1 when currency is the trip's base currency"
		}
		d.FxRate, d.FxSource = "", nil
	} else {
		if d.FxRate == "" {
			f["fx_rate"] = "required when currency differs from the trip's base currency"
		} else if i, _, _ := strings.Cut(d.FxRate, "."); len(i) > 10 {
			f["fx_rate"] = "must be > 0 with at most 10 integer and 8 decimal digits"
		}
		if d.FxSource == nil || !slices.Contains(fxSources, *d.FxSource) {
			f["fx_source"] = "must be trip, reference or manual"
		}
	}
	if d.Kind == "transfer" {
		if len(d.Payers) != 1 || len(d.Splits) != 1 || d.SplitMethod != SplitExact {
			f["splits"] = "a transfer has one payer, one receiver and split_method exact"
		} else {
			if d.Splits[0].InputValue == "" {
				d.Splits[0].InputValue = strconv.FormatInt(d.Amount, 10)
			}
			if strings.EqualFold(d.Payers[0].MemberID, d.Splits[0].MemberID) {
				f["splits"] = "the receiver must differ from the giver"
			}
		}
	}
	// Canonical lowercase ids: the split algorithm orders by member_id string.
	canon := func(name string, i int, id *string) {
		u, err := uuid.Parse(*id)
		if err != nil {
			f[name+"["+strconv.Itoa(i)+"].member_id"] = "must be a UUID"
			return
		}
		*id = u.String()
	}
	for i := range d.Payers {
		canon("payers", i, &d.Payers[i].MemberID)
	}
	for i := range d.Splits {
		canon("splits", i, &d.Splits[i].MemberID)
	}
	if len(f) > 0 {
		return SplitResult{}, apperr.Validation(f)
	}

	ms, err := s.trips.SyncMembers(ctx, tx, tripID, nil)
	if err != nil {
		return SplitResult{}, err
	}
	allowed := map[string]bool{}
	for _, m := range ms {
		if (m.LeftAt == nil && m.MergedIntoMemberID == nil) || keep[m.ID.String()] {
			allowed[m.ID.String()] = true
		}
	}
	check := func(name string, i int, id string) {
		if !allowed[id] {
			f[name+"["+strconv.Itoa(i)+"].member_id"] = "not an active member of this trip"
		}
	}
	for i, p := range d.Payers {
		check("payers", i, p.MemberID)
	}
	for i, sp := range d.Splits {
		check("splits", i, sp.MemberID)
	}
	if len(f) > 0 {
		return SplitResult{}, apperr.Validation(f)
	}
	return ComputeSplit(SplitRequest{Amount: d.Amount, Currency: d.Currency, BaseCurrency: base, FxRate: d.FxRate,
		Payers: d.Payers, SplitMethod: d.SplitMethod, Splits: d.Splits})
}

func sameDecimal(a, b string) bool {
	if a == b {
		return true
	}
	x, ok1 := new(big.Rat).SetString(a)
	y, ok2 := new(big.Rat).SetString(b)
	return ok1 && ok2 && x.Cmp(y) == 0
}

// trimDecimal drops trailing zeros of a numeric's text ("720.00000000" → "720").
func trimDecimal(s string) string {
	if !strings.Contains(s, ".") {
		return s
	}
	return strings.TrimRight(strings.TrimRight(s, "0"), ".")
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

func ptr[T any](v T) *T { return &v }
