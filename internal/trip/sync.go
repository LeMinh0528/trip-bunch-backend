package trip

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Read-only views for the Sync infrastructure (delta pull, realtime), in the caller's transaction.
// Same mapping as the REST responses, so /changes data equals what GET /trips/{id}… returns.

// SyncTrip is the trip as one member sees it (me, favorite); deleted trips included (tombstones).
func (s *Service) SyncTrip(ctx context.Context, tx pgx.Tx, tripID, viewerMemberID uuid.UUID) (Trip, error) {
	return s.tripView(ctx, tx, tripID, viewerMemberID)
}

// SyncMembers returns the trip's members with these ids, or every member (left and merged too) when ids is nil.
func (s *Service) SyncMembers(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, ids []uuid.UUID) ([]Member, error) {
	if ids == nil {
		return s.members(ctx, tx, `trip_id = $1`, tripID)
	}
	return s.members(ctx, tx, `trip_id = $1 AND id = ANY($2)`, tripID, ids)
}

// SyncFxRates is the trip's whole rate table (entity trip_fx_rates, id = trip_id).
func (s *Service) SyncFxRates(ctx context.Context, tx pgx.Tx, tripID uuid.UUID) (TripFxRates, error) {
	return fxRates(ctx, tx, TripRef{TripID: tripID})
}

// ActiveMemberCount counts the trip's active members (Owner, Participants, placeholders): the per_person
// multiplier of the estimated budget (FR-MAP-21).
func (s *Service) ActiveMemberCount(ctx context.Context, tx pgx.Tx, tripID uuid.UUID) (int, error) {
	var n int
	err := tx.QueryRow(ctx, `SELECT count(*) FROM trip.trip_members
		WHERE trip_id = $1 AND left_at IS NULL AND merged_into_member_id IS NULL`, tripID).Scan(&n)
	return n, err
}

// ReferenceRates returns the reference rates per USD (FR-TRIP-19), empty until the daily FX job exists.
func (s *Service) ReferenceRates(ctx context.Context, tx pgx.Tx) (map[string]string, error) {
	rows, _ := tx.Query(ctx, `SELECT currency, per_usd::text FROM trip.fx_reference_rates`)
	out := map[string]string{}
	var cur, rate string
	_, err := pgx.ForEachRow(rows, []any{&cur, &rate}, func() error { out[cur] = rate; return nil })
	return out, err
}

// MemberTrips returns every non-deleted trip where userID is an active member, as that member sees it
// (no member preview); for GET /me/stats.
func (s *Service) MemberTrips(ctx context.Context, tx pgx.Tx, userID uuid.UUID) ([]Trip, error) {
	rows, _ := tx.Query(ctx, `SELECT `+tripCols+` FROM trip.trips t JOIN trip.trip_members m ON m.trip_id = t.id
		WHERE t.deleted_at IS NULL AND m.user_id = $1 AND m.left_at IS NULL`, userID)
	return pgx.CollectRows(rows, scanTrip)
}

// TripCurrency returns the trip's base_currency (Settlement's MEMBER_HAS_BALANCE details).
func (s *Service) TripCurrency(ctx context.Context, tx pgx.Tx, tripID uuid.UUID) (string, error) {
	var c string
	err := tx.QueryRow(ctx, `SELECT base_currency FROM trip.trips WHERE id = $1`, tripID).Scan(&c)
	return c, err
}
