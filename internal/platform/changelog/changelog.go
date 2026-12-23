// Package changelog appends platform.change_log rows, the delta-pull feed of every domain (FR-SYNC-21,
// BACKEND §3, §4.2). Each domain calls Append in the transaction of its write.
package changelog

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Append writes one change_log row for the trip: seq comes from trips.change_seq in the same transaction,
// version is nil for entities without one (trip_fx_rates, place_votes). It also NOTIFYs trip_events
// "trip_id:seq"; Postgres delivers it only on commit, so the realtime hub (internal/sync) never announces a
// rolled-back change.
// ponytail: NOTIFY from the writing tx instead of the worker's realtime.fanout job (BACKEND §8); move it
// there when River exists if write latency matters.
func Append(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, entity string, id uuid.UUID, op string, version *int) error {
	_, err := tx.Exec(ctx, `
		WITH s AS (UPDATE trip.trips SET change_seq = change_seq + 1 WHERE id = $1 RETURNING change_seq),
		     c AS (INSERT INTO platform.change_log (trip_id, seq, entity, entity_id, op, version)
		           SELECT $1, change_seq, $2, $3, $4, $5 FROM s RETURNING seq)
		SELECT pg_notify('trip_events', $1::text || ':' || seq) FROM c`, tripID, entity, id, op, version)
	return err
}

// JoinRequestChanged NOTIFYs trip_events "trip_id:jr:request_id": the realtime hub sends join_request.changed to
// the trip's Owner only, with no change_log row (BACKEND_CONTRACTS §9.6). Delivered on commit, like Append.
func JoinRequestChanged(ctx context.Context, tx pgx.Tx, tripID, requestID uuid.UUID) error {
	_, err := tx.Exec(ctx, `SELECT pg_notify('trip_events', $1::text || ':jr:' || $2::text)`, tripID, requestID)
	return err
}
