// Package history is the History domain (Domain Requirements §12): append-only activity log
// written by a River worker from domain events (not built yet), read by GET /history.
//
// Placeholder: returns NOT_IMPLEMENTED; query fields arrive with the oapi-codegen types (ADR-004).
package history

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/trip"
)

type Service struct {
	pool  *pgxpool.Pool
	trips *trip.Service // AssertCan
}

func NewService(pool *pgxpool.Pool, trips *trip.Service) *Service {
	return &Service{pool: pool, trips: trips}
}

// HistoryPage is the openapi schema of the same name.
type HistoryPage struct{}

// ListInput fields: TripID + ?category&member&cursor&limit.
type ListInput struct{ TripID uuid.UUID }

func (s *Service) List(ctx context.Context, actor auth.Actor, in ListInput) (HistoryPage, error) {
	return HistoryPage{}, apperr.NotImplementedYet("history.List")
}
