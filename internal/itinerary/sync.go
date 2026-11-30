package itinerary

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Read-only views for the Sync infrastructure (delta pull, realtime), in the caller's transaction, with the
// REST mapping. ids nil = every current row of the trip (snapshot); with ids, deleted places are included
// (their change is a delete, sync sends no data).

func (s *Service) SyncDays(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, ids []uuid.UUID) ([]TripDay, error) {
	if ids == nil {
		return days(ctx, tx, `trip_id = $1`, tripID)
	}
	return days(ctx, tx, `trip_id = $1 AND id = ANY($2)`, tripID, ids)
}

func (s *Service) SyncPlaces(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, ids []uuid.UUID) ([]Place, error) {
	if ids == nil {
		return places(ctx, tx, `p.trip_id = $1 AND p.deleted_at IS NULL`, tripID)
	}
	return places(ctx, tx, `p.trip_id = $1 AND p.id = ANY($2)`, tripID, ids)
}

// SyncVotes: entity place_votes, id = place_id, the place's whole vote list (clients replace it). Snapshot =
// live places with ≥ 1 vote; with ids, every existing place of ids, an empty list when its votes are gone.
func (s *Service) SyncVotes(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, ids []uuid.UUID) ([]PlaceVotes, error) {
	if ids == nil {
		return votes(ctx, tx, `p.trip_id = $1 AND p.deleted_at IS NULL`, tripID)
	}
	vs, err := votes(ctx, tx, `p.trip_id = $1 AND p.id = ANY($2)`, tripID, ids)
	if err != nil {
		return nil, err
	}
	has := map[uuid.UUID]bool{}
	for _, v := range vs {
		has[v.PlaceID] = true
	}
	rows, _ := tx.Query(ctx, `SELECT id FROM itinerary.places WHERE trip_id = $1 AND id = ANY($2)`, tripID, ids)
	existing, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	for _, id := range existing {
		if !has[id] {
			vs = append(vs, PlaceVotes{PlaceID: id, MemberIDs: []uuid.UUID{}, Votes: []Vote{}})
		}
	}
	return vs, err
}
