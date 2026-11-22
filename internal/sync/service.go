// Package sync is the Sync infrastructure (Domain Requirements §9): delta pull /changes and,
// later, the /ws realtime hub. It may read every domain's tables through its own SELECT-only
// queries but never writes them (BACKEND §2.2).
//
// Placeholder: returns NOT_IMPLEMENTED; query fields arrive with the oapi-codegen types (ADR-004).
package sync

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
	trips *trip.Service // active-member check (FR-SYNC-23)
}

func NewService(pool *pgxpool.Pool, trips *trip.Service) *Service {
	return &Service{pool: pool, trips: trips}
}

// ChangePage is the openapi schema of the same name.
type ChangePage struct{}

// GetChangesInput fields: TripID + ?since&limit.
type GetChangesInput struct{ TripID uuid.UUID }

func (s *Service) GetChanges(ctx context.Context, actor auth.Actor, in GetChangesInput) (ChangePage, error) {
	return ChangePage{}, apperr.NotImplementedYet("sync.GetChanges")
}
