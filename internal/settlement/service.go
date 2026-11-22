// Package settlement is the Settlement domain (Domain Requirements §6): balances (§6.4.1),
// the settlement plan (§6.4.2, settle.go), mark-paid and the PDF report.
// Implements the trip.MemberRemovalGuard port.
//
// Placeholder: every service method returns NOT_IMPLEMENTED (settle.go is real). Response types
// are named after their openapi schema and stay empty until implemented; query fields arrive
// with the oapi-codegen types (ADR-004).
package settlement

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/expense"
	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/trip"
)

type Service struct {
	pool     *pgxpool.Pool
	trips    *trip.Service    // AssertCan
	expenses *expense.Service // GetLedger
}

func NewService(pool *pgxpool.Pool, trips *trip.Service, expenses *expense.Service) *Service {
	return &Service{pool: pool, trips: trips, expenses: expenses}
}

// Response types (openapi schemas).
type (
	Balances         struct{}
	BalanceBreakdown struct{}
	SettlementPlan   struct{}
	Settlement       struct{}
	ReportJob        struct{} // 202 body { job_id }
	ReportStatus     struct{}
)

// Path-only inputs.
type (
	TripRef       struct{ TripID uuid.UUID }
	MemberRef     struct{ TripID, MemberID uuid.UUID }
	SettlementRef struct{ SettlementID uuid.UUID }
	ReportRef     struct{ JobID uuid.UUID }
)

// GetPlanInput fields: TripID + ?preview.
type GetPlanInput struct{ TripID uuid.UUID }

func (s *Service) GetBalances(ctx context.Context, actor auth.Actor, in TripRef) (Balances, error) {
	return Balances{}, apperr.NotImplementedYet("settlement.GetBalances")
}

func (s *Service) GetBalanceBreakdown(ctx context.Context, actor auth.Actor, in MemberRef) (BalanceBreakdown, error) {
	return BalanceBreakdown{}, apperr.NotImplementedYet("settlement.GetBalanceBreakdown")
}

func (s *Service) GetPlan(ctx context.Context, actor auth.Actor, in GetPlanInput) (SettlementPlan, error) {
	return SettlementPlan{}, apperr.NotImplementedYet("settlement.GetPlan")
}

func (s *Service) MarkPaid(ctx context.Context, actor auth.Actor, in SettlementRef) (Settlement, error) {
	return Settlement{}, apperr.NotImplementedYet("settlement.MarkPaid")
}

func (s *Service) UnmarkPaid(ctx context.Context, actor auth.Actor, in SettlementRef) (Settlement, error) {
	return Settlement{}, apperr.NotImplementedYet("settlement.UnmarkPaid")
}

// RequestReport inserts River job trip_report (BACKEND §9).
func (s *Service) RequestReport(ctx context.Context, actor auth.Actor, in TripRef) (ReportJob, error) {
	return ReportJob{}, apperr.NotImplementedYet("settlement.RequestReport")
}

// GetReport reads the job state from river_job (BACKEND §9).
func (s *Service) GetReport(ctx context.Context, actor auth.Actor, in ReportRef) (ReportStatus, error) {
	return ReportStatus{}, apperr.NotImplementedYet("settlement.GetReport")
}

// CheckMemberRemoval implements trip.MemberRemovalGuard: balance ≠ 0 → MEMBER_HAS_BALANCE.
func (s *Service) CheckMemberRemoval(ctx context.Context, tx pgx.Tx, tripID, memberID uuid.UUID) error {
	return apperr.NotImplementedYet("settlement.CheckMemberRemoval")
}
