package itinerary

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"tripbunch/backend/internal/platform/changelog"
)

// DatesChanged is Itinerary's synchronous handler of trip.trip.created / trip.trip.dates_changed, run in
// Trip's transaction (FR-MAP-01, BACKEND_CONTRACTS §3.7; wired to trip.Service.DatesChanged). Days follow
// their order, not the calendar: day i keeps its id, note and places, date := start + (i − 1). More days →
// empty days at the end; fewer → the last days go: their `place`s move to the Wishlist (time, duration and
// costs kept) and are returned, their budget items move to the last remaining day (FR-MAP-22). No start
// date → no days: every place goes to the Wishlist, budget items stay with day_id null and join the last day
// when the trip has days again. No end date → as many days as there are (at least the start day).
func (s *Service) DatesChanged(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, start, end *string) ([]uuid.UUID, error) {
	rows, _ := tx.Query(ctx, `SELECT id, date::text, version FROM itinerary.trip_days WHERE trip_id = $1 ORDER BY date`, tripID)
	type day struct {
		ID      uuid.UUID
		Date    string
		Version int
	}
	cur, err := pgx.CollectRows(rows, pgx.RowToStructByPos[day])
	if err != nil {
		return nil, err
	}

	n := 0
	var first time.Time
	if start != nil {
		if first, err = time.Parse(time.DateOnly, *start); err != nil {
			return nil, err
		}
		n = max(len(cur), 1)
		if end != nil {
			last, err := time.Parse(time.DateOnly, *end)
			if err != nil {
				return nil, err
			}
			n = int(last.Sub(first).Hours()/24) + 1
		}
	}
	date := func(i int) string { return first.AddDate(0, 0, i).Format(time.DateOnly) }

	// Shift kept days (UNIQUE (trip_id, date) is deferred, so a whole-trip shift commits fine).
	for i := 0; i < min(n, len(cur)); i++ {
		if cur[i].Date == date(i) {
			continue
		}
		var v int
		if err := tx.QueryRow(ctx, `UPDATE itinerary.trip_days SET date = $2::date, updated_at = now(), version = version + 1
			WHERE id = $1 RETURNING version`, cur[i].ID, date(i)).Scan(&v); err != nil {
			return nil, err
		}
		if err := changelog.Append(ctx, tx, tripID, "trip_days", cur[i].ID, "upsert", &v); err != nil {
			return nil, err
		}
	}
	lastDay := (*uuid.UUID)(nil)
	if n > 0 && len(cur) > 0 {
		lastDay = &cur[min(n, len(cur))-1].ID
	}
	for i := len(cur); i < n; i++ {
		id := uuid.Must(uuid.NewV7())
		if _, err := tx.Exec(ctx, `INSERT INTO itinerary.trip_days (id, trip_id, date) VALUES ($1, $2, $3::date)`, id, tripID, date(i)); err != nil {
			return nil, err
		}
		if err := changelog.Append(ctx, tx, tripID, "trip_days", id, "upsert", ptr(1)); err != nil {
			return nil, err
		}
		lastDay = &id
	}

	moved := []uuid.UUID{}
	if n < len(cur) {
		gone := make([]uuid.UUID, 0, len(cur)-n)
		for _, d := range cur[n:] {
			gone = append(gone, d.ID)
		}
		if moved, err = movePlaces(ctx, tx, tripID, nil, `kind = 'place' AND day_id = ANY($3)`, gone); err != nil {
			return nil, err
		}
		// Budget items never go to the Wishlist: to the last remaining day, or no day at all (FR-MAP-22).
		if _, err := movePlaces(ctx, tx, tripID, lastDay, `kind = 'budget_item' AND day_id = ANY($3)`, gone); err != nil {
			return nil, err
		}
		for _, d := range cur[n:] {
			if _, err := tx.Exec(ctx, `DELETE FROM itinerary.trip_days WHERE id = $1`, d.ID); err != nil {
				return nil, err
			}
			if err := changelog.Append(ctx, tx, tripID, "trip_days", d.ID, "delete", &d.Version); err != nil {
				return nil, err
			}
		}
	}
	if lastDay != nil { // the trip has days (again): day-less budget items join the last one
		if _, err := movePlaces(ctx, tx, tripID, lastDay, `kind = 'budget_item' AND day_id IS NULL`); err != nil {
			return nil, err
		}
	}
	return moved, nil
}

// movePlaces sets day_id of the trip's live places matching where (extra args from $3) and logs each change; returns
// their ids in day / position order. day_id is recorded in field_versions (BR-MAP-02).
func movePlaces(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, dayID *uuid.UUID, where string, args ...any) ([]uuid.UUID, error) {
	rows, _ := tx.Query(ctx, `
		WITH m AS (
			UPDATE itinerary.places SET day_id = $2, updated_at = now(), version = version + 1,
				field_versions = field_versions || jsonb_build_object('day_id', version + 1)
			WHERE trip_id = $1 AND deleted_at IS NULL AND `+where+`
			RETURNING id, version, position)
		SELECT id, version FROM m ORDER BY position, id`, append([]any{tripID, dayID}, args...)...)
	var ids []uuid.UUID
	var versions []int
	var id uuid.UUID
	var v int
	if _, err := pgx.ForEachRow(rows, []any{&id, &v}, func() error {
		ids, versions = append(ids, id), append(versions, v)
		return nil
	}); err != nil {
		return nil, err
	}
	for i, id := range ids {
		if err := changelog.Append(ctx, tx, tripID, "places", id, "upsert", &versions[i]); err != nil {
			return nil, err
		}
	}
	if ids == nil {
		ids = []uuid.UUID{}
	}
	return ids, nil
}
