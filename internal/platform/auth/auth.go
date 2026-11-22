// Package auth carries the authenticated caller through context.
// It lives in platform (not httpx) so domain services and River workers can take an Actor
// without importing HTTP code.
package auth

import (
	"context"

	"github.com/google/uuid"
)

// Actor is who is calling, taken from the verified JWT (sub, sid). member_id is never trusted
// from the client: domains resolve it per trip via trip.Service.AssertCan (NFR-03).
type Actor struct {
	UserID    uuid.UUID
	SessionID uuid.UUID
}

type ctxKey struct{}

func WithActor(ctx context.Context, a Actor) context.Context {
	return context.WithValue(ctx, ctxKey{}, a)
}

// FromContext reports false when no verified actor is present.
func FromContext(ctx context.Context) (Actor, bool) {
	a, ok := ctx.Value(ctxKey{}).(Actor)
	return a, ok
}
