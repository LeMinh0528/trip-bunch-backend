// Package events is the asynchronous outbox of BACKEND §5 / ADR-003: a domain event is a River job inserted
// with InsertTx in the writer's transaction, so it exists exactly when the write commits. Workers (History,
// later Notification) consume it. Synchronous handlers are not here: they are func hooks wired in cmd/server.
package events

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

// Event is one domain event (BACKEND_CONTRACTS §1.2). Data holds the values readers show, people by member_id
// (BR-HIS-01).
type Event struct {
	EventID       uuid.UUID      `json:"event_id"`
	Type          string         `json:"type"` // e.g. expense.expense.created
	TripID        uuid.UUID      `json:"trip_id"`
	ActorMemberID *uuid.UUID     `json:"actor_member_id"` // nil = "Hệ thống"
	EntityID      uuid.UUID      `json:"entity_id"`
	Data          map[string]any `json:"data"`
	OccurredAt    time.Time      `json:"occurred_at"`
}

// Kind is the River job kind of every domain event.
func (Event) Kind() string { return "domain_event" }

// InsertOpts: a replayed event_id is inserted once (BACKEND §5 UniqueOpts).
func (Event) InsertOpts() river.InsertOpts {
	return river.InsertOpts{UniqueOpts: river.UniqueOpts{ByArgs: true}}
}

// Outbox inserts the jobs; set once by cmd/server. nil (unit tests) makes Publish a no-op.
// ponytail: package-level client instead of passing it to every service; inject it if a second client appears.
var Outbox *river.Client[pgx.Tx]

// Publish puts e on the outbox in tx. Missing event_id → new UUID v7; occurred_at missing or later than the
// server clock → now (FR-HIS-07).
func Publish(ctx context.Context, tx pgx.Tx, e Event) error {
	if Outbox == nil {
		return nil
	}
	if e.EventID == uuid.Nil {
		e.EventID = uuid.Must(uuid.NewV7())
	}
	if now := time.Now(); e.OccurredAt.IsZero() || e.OccurredAt.After(now) {
		e.OccurredAt = now
	}
	if e.Data == nil {
		e.Data = map[string]any{}
	}
	_, err := Outbox.InsertTx(ctx, tx, e, nil)
	return err
}

// At returns *t, or the zero time (Publish then uses now).
func At(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}
