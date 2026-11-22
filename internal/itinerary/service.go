// Package itinerary is the Itinerary domain (Domain Requirements §3, no check-in in 1.0.0):
// trip days, places (incl. Wishlist and budget items), "Muốn đi" votes, estimated budget.
//
// Placeholder: every method returns NOT_IMPLEMENTED. Response types are named after their
// openapi schema and stay empty until implemented; query and body fields arrive with the
// oapi-codegen types (ADR-004).
package itinerary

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
	trips *trip.Service // AssertCan, lock state
}

func NewService(pool *pgxpool.Pool, trips *trip.Service) *Service {
	return &Service{pool: pool, trips: trips}
}

// Response types (openapi schemas).
type (
	Itinerary  struct{}
	TripDay    struct{}
	Place      struct{}
	TripBudget struct{}
)

// Path-only inputs.
type (
	TripRef  struct{ TripID uuid.UUID }
	PlaceRef struct{ PlaceID uuid.UUID }
)

// Inputs with a body or query. Fields: openapi request of the same operation.
type (
	UpdateDayInput   struct{ TripID, DayID uuid.UUID } // + TripDayUpdate
	CreatePlaceInput struct{ TripID uuid.UUID }        // + PlaceCreate, X-Client-At
	UpdatePlaceInput struct{ PlaceID uuid.UUID }       // + PlaceUpdate, X-Client-At
	DeletePlaceInput struct{ PlaceID uuid.UUID }       // + ?version, X-Client-At
)

func (s *Service) GetItinerary(ctx context.Context, actor auth.Actor, in TripRef) (Itinerary, error) {
	return Itinerary{}, apperr.NotImplementedYet("itinerary.GetItinerary")
}

func (s *Service) AddDay(ctx context.Context, actor auth.Actor, in TripRef) (TripDay, error) {
	return TripDay{}, apperr.NotImplementedYet("itinerary.AddDay")
}

func (s *Service) UpdateDay(ctx context.Context, actor auth.Actor, in UpdateDayInput) (TripDay, error) {
	return TripDay{}, apperr.NotImplementedYet("itinerary.UpdateDay")
}

// CreatePlace is idempotent on the client id: 201 when created, 200 on replay.
func (s *Service) CreatePlace(ctx context.Context, actor auth.Actor, in CreatePlaceInput) (Place, error) {
	return Place{}, apperr.NotImplementedYet("itinerary.CreatePlace")
}

func (s *Service) UpdatePlace(ctx context.Context, actor auth.Actor, in UpdatePlaceInput) (Place, error) {
	return Place{}, apperr.NotImplementedYet("itinerary.UpdatePlace")
}

func (s *Service) DeletePlace(ctx context.Context, actor auth.Actor, in DeletePlaceInput) error {
	return apperr.NotImplementedYet("itinerary.DeletePlace")
}

func (s *Service) VotePlace(ctx context.Context, actor auth.Actor, in PlaceRef) error {
	return apperr.NotImplementedYet("itinerary.VotePlace")
}

func (s *Service) UnvotePlace(ctx context.Context, actor auth.Actor, in PlaceRef) error {
	return apperr.NotImplementedYet("itinerary.UnvotePlace")
}

func (s *Service) GetBudget(ctx context.Context, actor auth.Actor, in TripRef) (TripBudget, error) {
	return TripBudget{}, apperr.NotImplementedYet("itinerary.GetBudget")
}
