// Package trip is the Trip domain (Domain Requirements §2): trip lifecycle, members, join
// links and requests, fx rates. Other domains import trip (never the reverse, BACKEND §2.2).
//
// Placeholder: every method returns NOT_IMPLEMENTED. Response types are named after their
// openapi schema and stay empty until implemented; query and body fields arrive with the
// oapi-codegen types (ADR-004).
package trip

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
)

// Ports (BACKEND §2.2): declared here, implemented by the lower domain, wired in cmd/server.
// The only interfaces allowed in the domains.

// MemberRemovalGuard is implemented by settlement: a member with a non-zero balance cannot be
// removed → 409 MEMBER_HAS_BALANCE (FR-MEM-06).
type MemberRemovalGuard interface {
	CheckMemberRemoval(ctx context.Context, tx pgx.Tx, tripID, memberID uuid.UUID) error
}

// BaseCurrencyGuard is implemented by expense: base_currency cannot change once the trip has
// expenses (FR-TRIP-03).
type BaseCurrencyGuard interface {
	CheckBaseCurrencyChange(ctx context.Context, tx pgx.Tx, tripID uuid.UUID) error
}

type Service struct {
	pool *pgxpool.Pool

	// Set by cmd/server after the lower domains exist.
	MemberRemoval MemberRemovalGuard
	BaseCurrency  BaseCurrencyGuard
}

func NewService(pool *pgxpool.Pool) *Service { return &Service{pool: pool} }

// Response types (openapi schemas).
type (
	Trip        struct{}
	TripPage    struct{}
	TripCreated struct{}
	TripUpdated struct{}
	TripFxRates struct{}
	FxReference struct{}
	Member      struct{}
	JoinLink    struct{}
	JoinPreview struct{}
	JoinRequest struct{}
)

// Path-only inputs.
type (
	TripRef        struct{ TripID uuid.UUID }
	MemberRef      struct{ TripID, MemberID uuid.UUID }
	JoinTokenRef   struct{ Token string }
	JoinRequestRef struct{ RequestID uuid.UUID }
)

// Inputs with a body or query. Fields: openapi request of the same operation.
type (
	ListTripsInput         struct{}                             // ?group&archived&favorite&cursor&limit
	CreateTripInput        struct{}                             // TripCreate
	UpdateTripInput        struct{ TripID uuid.UUID }           // + TripUpdate
	UpdateFxRatesInput     struct{ TripID uuid.UUID }           // + TripFxRatesUpdate
	AddPlaceholderInput    struct{ TripID uuid.UUID }           // + PlaceholderCreate
	UpdateMemberInput      struct{ TripID, MemberID uuid.UUID } // + MemberUpdate
	TransferOwnerInput     struct{ TripID uuid.UUID }           // + body
	MergePlaceholderInput  struct{ TripID, MemberID uuid.UUID } // + PlaceholderMerge
	CreateJoinRequestInput struct{ Token string }               // + JoinRequestCreate
	ListJoinRequestsInput  struct{ TripID uuid.UUID }           // + ?status
)

// AssertCan is the shared permission + lock check every domain calls first inside its
// transaction (BACKEND §3); it returns the actor's member_id in the trip.
func (s *Service) AssertCan(ctx context.Context, tx pgx.Tx, actor auth.Actor, tripID uuid.UUID, action string) (uuid.UUID, error) {
	return uuid.Nil, apperr.NotImplementedYet("trip.AssertCan")
}

func (s *Service) ListTrips(ctx context.Context, actor auth.Actor, in ListTripsInput) (TripPage, error) {
	return TripPage{}, apperr.NotImplementedYet("trip.ListTrips")
}

// CreateTrip is idempotent on the client id (FR-SYNC-20): 201 when created, 200 on replay.
func (s *Service) CreateTrip(ctx context.Context, actor auth.Actor, in CreateTripInput) (TripCreated, error) {
	return TripCreated{}, apperr.NotImplementedYet("trip.CreateTrip")
}

func (s *Service) GetTrip(ctx context.Context, actor auth.Actor, in TripRef) (Trip, error) {
	return Trip{}, apperr.NotImplementedYet("trip.GetTrip")
}

func (s *Service) UpdateTrip(ctx context.Context, actor auth.Actor, in UpdateTripInput) (TripUpdated, error) {
	return TripUpdated{}, apperr.NotImplementedYet("trip.UpdateTrip")
}

func (s *Service) DeleteTrip(ctx context.Context, actor auth.Actor, in TripRef) error {
	return apperr.NotImplementedYet("trip.DeleteTrip")
}

func (s *Service) FavoriteTrip(ctx context.Context, actor auth.Actor, in TripRef) error {
	return apperr.NotImplementedYet("trip.FavoriteTrip")
}

func (s *Service) UnfavoriteTrip(ctx context.Context, actor auth.Actor, in TripRef) error {
	return apperr.NotImplementedYet("trip.UnfavoriteTrip")
}

func (s *Service) StartTrip(ctx context.Context, actor auth.Actor, in TripRef) (Trip, error) {
	return Trip{}, apperr.NotImplementedYet("trip.StartTrip")
}

func (s *Service) EndTrip(ctx context.Context, actor auth.Actor, in TripRef) (Trip, error) {
	return Trip{}, apperr.NotImplementedYet("trip.EndTrip")
}

func (s *Service) ReopenTrip(ctx context.Context, actor auth.Actor, in TripRef) (Trip, error) {
	return Trip{}, apperr.NotImplementedYet("trip.ReopenTrip")
}

func (s *Service) ArchiveTrip(ctx context.Context, actor auth.Actor, in TripRef) (Trip, error) {
	return Trip{}, apperr.NotImplementedYet("trip.ArchiveTrip")
}

func (s *Service) UnarchiveTrip(ctx context.Context, actor auth.Actor, in TripRef) (Trip, error) {
	return Trip{}, apperr.NotImplementedYet("trip.UnarchiveTrip")
}

func (s *Service) GetFxRates(ctx context.Context, actor auth.Actor, in TripRef) (TripFxRates, error) {
	return TripFxRates{}, apperr.NotImplementedYet("trip.GetFxRates")
}

func (s *Service) UpdateFxRates(ctx context.Context, actor auth.Actor, in UpdateFxRatesInput) (TripFxRates, error) {
	return TripFxRates{}, apperr.NotImplementedYet("trip.UpdateFxRates")
}

func (s *Service) GetFxReference(ctx context.Context, actor auth.Actor) (FxReference, error) {
	return FxReference{}, apperr.NotImplementedYet("trip.GetFxReference")
}

func (s *Service) ListMembers(ctx context.Context, actor auth.Actor, in TripRef) ([]Member, error) {
	return nil, apperr.NotImplementedYet("trip.ListMembers")
}

// AddPlaceholder is idempotent on the client id: 201 when created, 200 on replay.
func (s *Service) AddPlaceholder(ctx context.Context, actor auth.Actor, in AddPlaceholderInput) (Member, error) {
	return Member{}, apperr.NotImplementedYet("trip.AddPlaceholder")
}

func (s *Service) UpdateMember(ctx context.Context, actor auth.Actor, in UpdateMemberInput) (Member, error) {
	return Member{}, apperr.NotImplementedYet("trip.UpdateMember")
}

// RemoveMember must call s.MemberRemoval.CheckMemberRemoval inside its transaction.
func (s *Service) RemoveMember(ctx context.Context, actor auth.Actor, in MemberRef) error {
	return apperr.NotImplementedYet("trip.RemoveMember")
}

func (s *Service) LeaveTrip(ctx context.Context, actor auth.Actor, in TripRef) error {
	return apperr.NotImplementedYet("trip.LeaveTrip")
}

func (s *Service) TransferOwner(ctx context.Context, actor auth.Actor, in TransferOwnerInput) error {
	return apperr.NotImplementedYet("trip.TransferOwner")
}

func (s *Service) MergePlaceholder(ctx context.Context, actor auth.Actor, in MergePlaceholderInput) error {
	return apperr.NotImplementedYet("trip.MergePlaceholder")
}

func (s *Service) UnassignMember(ctx context.Context, actor auth.Actor, in MemberRef) (Member, error) {
	return Member{}, apperr.NotImplementedYet("trip.UnassignMember")
}

func (s *Service) GetJoinLink(ctx context.Context, actor auth.Actor, in TripRef) (JoinLink, error) {
	return JoinLink{}, apperr.NotImplementedYet("trip.GetJoinLink")
}

func (s *Service) PreviewJoin(ctx context.Context, actor auth.Actor, in JoinTokenRef) (JoinPreview, error) {
	return JoinPreview{}, apperr.NotImplementedYet("trip.PreviewJoin")
}

func (s *Service) CreateJoinRequest(ctx context.Context, actor auth.Actor, in CreateJoinRequestInput) (JoinRequest, error) {
	return JoinRequest{}, apperr.NotImplementedYet("trip.CreateJoinRequest")
}

func (s *Service) ListJoinRequests(ctx context.Context, actor auth.Actor, in ListJoinRequestsInput) ([]JoinRequest, error) {
	return nil, apperr.NotImplementedYet("trip.ListJoinRequests")
}

func (s *Service) CancelJoinRequest(ctx context.Context, actor auth.Actor, in JoinRequestRef) error {
	return apperr.NotImplementedYet("trip.CancelJoinRequest")
}

func (s *Service) ApproveJoinRequest(ctx context.Context, actor auth.Actor, in JoinRequestRef) (Member, error) {
	return Member{}, apperr.NotImplementedYet("trip.ApproveJoinRequest")
}

func (s *Service) RejectJoinRequest(ctx context.Context, actor auth.Actor, in JoinRequestRef) error {
	return apperr.NotImplementedYet("trip.RejectJoinRequest")
}
