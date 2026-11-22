// Package user is the User domain (Domain Requirements §1): sign-in, sessions, profile,
// account deletion and personal data export.
//
// Placeholder: every method returns NOT_IMPLEMENTED. Response types are named after their
// openapi schema and stay empty until implemented; request body fields arrive with the
// oapi-codegen types (ADR-004).
package user

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
)

type Service struct {
	pool *pgxpool.Pool
}

func NewService(pool *pgxpool.Pool) *Service { return &Service{pool: pool} }

// Response types (openapi schemas).
type (
	AuthSession  struct{}
	User         struct{}
	ExportStatus struct{}
)

// Inputs. Fields: openapi request body of the same operation.
type (
	AuthGuestInput   struct{}                  // GuestAuthRequest
	AuthOAuthInput   struct{ Provider string } // + OAuthRequest
	AuthUpgradeInput struct{}                  // UpgradeRequest
	AuthRefreshInput struct{}                  // RefreshRequest
	LogoutInput      struct{}                  // LogoutRequest
	UpdateMeInput    struct{}                  // UserUpdate
	DeleteMeInput    struct{}                  // DeleteMeRequest
)

// AuthGuest, AuthOAuth and AuthRefresh are public: there is no actor yet.

func (s *Service) AuthGuest(ctx context.Context, in AuthGuestInput) (AuthSession, error) {
	return AuthSession{}, apperr.NotImplementedYet("user.AuthGuest")
}

func (s *Service) AuthOAuth(ctx context.Context, in AuthOAuthInput) (AuthSession, error) {
	return AuthSession{}, apperr.NotImplementedYet("user.AuthOAuth")
}

func (s *Service) AuthRefresh(ctx context.Context, in AuthRefreshInput) (AuthSession, error) {
	return AuthSession{}, apperr.NotImplementedYet("user.AuthRefresh")
}

func (s *Service) AuthUpgrade(ctx context.Context, actor auth.Actor, in AuthUpgradeInput) (AuthSession, error) {
	return AuthSession{}, apperr.NotImplementedYet("user.AuthUpgrade")
}

func (s *Service) Logout(ctx context.Context, actor auth.Actor, in LogoutInput) error {
	return apperr.NotImplementedYet("user.Logout")
}

func (s *Service) GetMe(ctx context.Context, actor auth.Actor) (User, error) {
	return User{}, apperr.NotImplementedYet("user.GetMe")
}

func (s *Service) UpdateMe(ctx context.Context, actor auth.Actor, in UpdateMeInput) (User, error) {
	return User{}, apperr.NotImplementedYet("user.UpdateMe")
}

func (s *Service) DeleteMe(ctx context.Context, actor auth.Actor, in DeleteMeInput) error {
	return apperr.NotImplementedYet("user.DeleteMe")
}

func (s *Service) RequestExport(ctx context.Context, actor auth.Actor) error {
	return apperr.NotImplementedYet("user.RequestExport")
}

func (s *Service) GetExport(ctx context.Context, actor auth.Actor) (ExportStatus, error) {
	return ExportStatus{}, apperr.NotImplementedYet("user.GetExport")
}
