// Package expense is the Expense domain (Domain Requirements §5): expenses and transfers,
// splits (split.go), revisions, summary and stats. Implements the trip.BaseCurrencyGuard port.
//
// Placeholder: every service method returns NOT_IMPLEMENTED (split.go is real). Response types
// are named after their openapi schema and stay empty until implemented; query and body fields
// arrive with the oapi-codegen types (ADR-004).
package expense

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/trip"
)

type Service struct {
	pool  *pgxpool.Pool
	trips *trip.Service // AssertCan, fx rates
}

func NewService(pool *pgxpool.Pool, trips *trip.Service) *Service {
	return &Service{pool: pool, trips: trips}
}

// LedgerEntry is one row of expense.expense_ledger: a balance change of a member in base
// currency. Σ Delta per trip = 0 (INV-EXP-4). Settlement reads it through GetLedger.
type LedgerEntry struct {
	MemberID string
	Delta    int64
}

// Response types (openapi schemas). SplitResult (split.go) is SplitPreview.
type (
	Expense         struct{}
	ExpensePage     struct{}
	ExpenseRevision struct{}
	ExpenseSummary  struct{}
	ExpenseStats    struct{}
	MyStats         struct{}
)

// Path-only inputs.
type (
	TripRef    struct{ TripID uuid.UUID }
	ExpenseRef struct{ ExpenseID uuid.UUID }
)

// Inputs with a body or query. Fields: openapi request of the same operation.
type (
	ListExpensesInput  struct{ TripID uuid.UUID }    // + ?category&payer&involves&cursor&limit
	CreateExpenseInput struct{ TripID uuid.UUID }    // + ExpenseCreate, X-Client-At
	UpdateExpenseInput struct{ ExpenseID uuid.UUID } // + ExpenseUpdate, X-Client-At
	DeleteExpenseInput struct{ ExpenseID uuid.UUID } // + ?version, X-Client-At
	MyStatsInput       struct{}                      // ?period&date&week_start
)

func (s *Service) ListExpenses(ctx context.Context, actor auth.Actor, in ListExpensesInput) (ExpensePage, error) {
	return ExpensePage{}, apperr.NotImplementedYet("expense.ListExpenses")
}

// CreateExpense is idempotent on the client id: 201 when created, 200 on replay.
func (s *Service) CreateExpense(ctx context.Context, actor auth.Actor, in CreateExpenseInput) (Expense, error) {
	return Expense{}, apperr.NotImplementedYet("expense.CreateExpense")
}

func (s *Service) GetExpense(ctx context.Context, actor auth.Actor, in ExpenseRef) (Expense, error) {
	return Expense{}, apperr.NotImplementedYet("expense.GetExpense")
}

func (s *Service) UpdateExpense(ctx context.Context, actor auth.Actor, in UpdateExpenseInput) (Expense, error) {
	return Expense{}, apperr.NotImplementedYet("expense.UpdateExpense")
}

func (s *Service) DeleteExpense(ctx context.Context, actor auth.Actor, in DeleteExpenseInput) error {
	return apperr.NotImplementedYet("expense.DeleteExpense")
}

func (s *Service) ListRevisions(ctx context.Context, actor auth.Actor, in ExpenseRef) ([]ExpenseRevision, error) {
	return nil, apperr.NotImplementedYet("expense.ListRevisions")
}

// PreviewSplit: the algorithm is real; switch the body to `return ComputeSplit(in)` once auth
// verifies the token.
func (s *Service) PreviewSplit(ctx context.Context, actor auth.Actor, in SplitRequest) (SplitResult, error) {
	return SplitResult{}, apperr.NotImplementedYet("expense.PreviewSplit")
}

func (s *Service) GetSummary(ctx context.Context, actor auth.Actor, in TripRef) (ExpenseSummary, error) {
	return ExpenseSummary{}, apperr.NotImplementedYet("expense.GetSummary")
}

func (s *Service) GetStats(ctx context.Context, actor auth.Actor, in TripRef) (ExpenseStats, error) {
	return ExpenseStats{}, apperr.NotImplementedYet("expense.GetStats")
}

func (s *Service) GetMyStats(ctx context.Context, actor auth.Actor, in MyStatsInput) (MyStats, error) {
	return MyStats{}, apperr.NotImplementedYet("expense.GetMyStats")
}

// GetLedger is the internal service Settlement uses for balances (BACKEND_CONTRACTS §5.6).
func (s *Service) GetLedger(ctx context.Context, tx pgx.Tx, tripID uuid.UUID) ([]LedgerEntry, error) {
	return nil, apperr.NotImplementedYet("expense.GetLedger")
}

// CheckBaseCurrencyChange implements trip.BaseCurrencyGuard.
func (s *Service) CheckBaseCurrencyChange(ctx context.Context, tx pgx.Tx, tripID uuid.UUID) error {
	return apperr.NotImplementedYet("expense.CheckBaseCurrencyChange")
}
