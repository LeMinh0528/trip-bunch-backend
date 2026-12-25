package itinerary

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/changelog"
	"tripbunch/backend/internal/platform/db"
	"tripbunch/backend/internal/platform/events"
	"tripbunch/backend/internal/trip"
)

// CreatePlace adds a place to a day (Owner) or to the Wishlist (day_id null, any member), or a budget item
// (Owner, needs a day) — FR-MAP-03, FR-MAP-08, FR-MAP-22. Idempotent on the client id (FR-SYNC-20): same id
// and same content → the stored place, created = false (200); other content → 409 VERSION_CONFLICT.
func (s *Service) CreatePlace(ctx context.Context, actor auth.Actor, in CreatePlaceInput) (out Place, created bool, err error) {
	if in.Kind == "" {
		in.Kind = "place"
	}
	if in.Category == "" {
		in.Category = "food"
	}
	d := placeData{in.DayID, in.Position, in.Name, in.Kind, in.PlannedStartTime, in.PlannedDurationMin,
		in.EstimatedCosts, in.Note, in.URL, in.Category, in.Address, in.Location}
	f := fields{}
	if in.ID == uuid.Nil {
		f["id"] = "required"
	}
	d.normalize(f)
	if d.Kind == "budget_item" && d.DayID == nil {
		f["day_id"] = "a budget item needs a day"
	}
	if err := f.err(); err != nil {
		return out, false, err
	}
	action := "wishlist.edit_own"
	if d.DayID != nil || d.Kind == "budget_item" {
		action = "itinerary.edit"
	}

	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.trips.AssertAccess(ctx, tx, actor, in.TripID, action)
		if err != nil {
			return err
		}
		if a.Status == "settling" { // only notes change while settling (BR-MAP-01)
			return errLocked
		}
		existing, err := place(ctx, tx, in.ID)
		switch {
		case err == nil:
			if existing.TripID == in.TripID && existing.CreatedByMemberID == a.MemberID &&
				existing.DeletedAt == nil && dataOf(existing).equal(d) {
				out = existing
				return nil
			}
			return apperr.New(apperr.VersionConflict, "a different place already uses this id")
		case !errors.Is(err, errPlace):
			return err
		}
		if err := checkDay(ctx, tx, in.TripID, d.DayID); err != nil {
			return err
		}
		lat, lng, manual := latLng(d.Location)
		if _, err := tx.Exec(ctx, `
			INSERT INTO itinerary.places (id, trip_id, day_id, position, name, kind, planned_start_time, planned_duration_min,
				note, url, category, address, from_wishlist, created_by_member_id, lat, lng, location_manual)
			VALUES ($1, $2, $3, $4, $5, $6, $7::time, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)`,
			in.ID, in.TripID, d.DayID, d.Position, d.Name, d.Kind, d.Start, d.Duration,
			d.Note, d.URL, d.Category, d.Address, d.DayID == nil, a.MemberID, lat, lng, manual); err != nil {
			return err
		}
		if err := insertCosts(ctx, tx, in.ID, d.Costs); err != nil {
			return err
		}
		if err := changelog.Append(ctx, tx, in.TripID, "places", in.ID, "upsert", ptr(1)); err != nil {
			return err
		}
		if err := publish(ctx, tx, in.TripID, "map.place.created", a.MemberID, in.ID,
			map[string]any{"name": d.Name, "kind": d.Kind, "day_id": d.DayID, "planned_start_time": d.Start}); err != nil {
			return err
		}
		out, err = place(ctx, tx, in.ID)
		created = true
		return err
	})
	return out, created, err
}

func insertCosts(ctx context.Context, tx pgx.Tx, placeID uuid.UUID, costs []EstimatedCost) error {
	for i, c := range costs {
		if _, err := tx.Exec(ctx, `INSERT INTO itinerary.place_estimated_costs (place_id, position, label, amount, currency, type)
			VALUES ($1, $2, $3, $4, $5, $6)`, placeID, i, c.Label, c.Amount, c.Currency, c.Type); err != nil {
			return err
		}
	}
	return nil
}

// UpdatePlace merges only the sent fields (BR-MAP-02): a field the client sends that someone else changed
// after the client's version → 409 VERSION_CONFLICT with details.current; otherwise the fields are applied
// on top of the newer place. Sending a field with its current value changes nothing. Permissions
// (BR-MAP-01): a day place, a budget item, moving between days / Wishlist, or someone else's Wishlist place
// need the Owner; a member edits their own Wishlist place. While settling only `note` changes.
func (s *Service) UpdatePlace(ctx context.Context, actor auth.Actor, in UpdatePlaceInput) (Place, error) {
	var out Place
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		tripID, err := tripOf(ctx, tx, in.PlaceID)
		if err != nil {
			return err
		}
		a, err := s.trips.AssertAccess(ctx, tx, actor, tripID, "wishlist.edit_own")
		if err != nil {
			return err
		}
		cur, err := place(ctx, tx, in.PlaceID)
		if err != nil {
			return err
		}
		if cur.DeletedAt != nil {
			return errPlace
		}

		f := fields{}
		next := dataOf(cur)
		next.Costs = slices.Clone(cur.EstimatedCosts)
		if in.DayID.Set {
			next.DayID = in.DayID.Val
		}
		setRequired(f, "position", in.Position, &next.Position)
		setRequired(f, "name", in.Name, &next.Name)
		setRequired(f, "kind", in.Kind, &next.Kind)
		setRequired(f, "category", in.Category, &next.Category)
		if in.PlannedStartTime.Set {
			next.Start = in.PlannedStartTime.Val
		}
		if in.PlannedDurationMin.Set {
			next.Duration = in.PlannedDurationMin.Val
		}
		if in.EstimatedCosts.Set {
			next.Costs = nil // null = []
			if in.EstimatedCosts.Val != nil {
				next.Costs = *in.EstimatedCosts.Val
			}
		}
		if in.Note.Set {
			next.Note = in.Note.Val
		}
		if in.URL.Set {
			next.URL = in.URL.Val
		}
		if in.Address.Set {
			next.Address = in.Address.Val
		}
		if in.Location.Set {
			next.Location = in.Location.Val
		}
		next.normalize(f)
		changed := changedFields(dataOf(cur), next)
		if next.Kind == "budget_item" && next.DayID == nil && (changed["day_id"] || changed["kind"]) {
			f["day_id"] = "a budget item cannot go to the Wishlist"
		}
		if err := f.err(); err != nil {
			return err
		}
		if len(changed) == 0 {
			out = cur
			return nil
		}

		needOwner := cur.DayID != nil || changed["day_id"] || cur.Kind == "budget_item" || next.Kind == "budget_item" ||
			cur.CreatedByMemberID != a.MemberID
		if needOwner && a.Role != "owner" {
			return errForbidden
		}
		if a.Status == "settling" && (len(changed) > 1 || !changed["note"]) {
			return errLocked
		}
		if in.Version < 1 || in.Version > cur.Version {
			return conflict(cur)
		}
		for name := range changed {
			if fieldVersion(cur, name) > in.Version {
				return conflict(cur)
			}
		}
		if changed["day_id"] {
			if err := checkDay(ctx, tx, tripID, next.DayID); err != nil {
				return err
			}
		}

		version := cur.Version + 1
		fv := map[string]int{}
		for k, v := range cur.fieldVersions {
			fv[k] = v
		}
		for name := range changed {
			fv[name] = version
		}
		lat, lng, manual := latLng(next.Location)
		if _, err := tx.Exec(ctx, `
			UPDATE itinerary.places SET day_id = $2, position = $3, name = $4, kind = $5, planned_start_time = $6::time,
				planned_duration_min = $7, note = $8, url = $9, category = $10, address = $11,
				updated_at = now(), version = $12, field_versions = $13, lat = $14, lng = $15,
				location_manual = $16
			WHERE id = $1`, in.PlaceID, next.DayID, next.Position, next.Name, next.Kind, next.Start, next.Duration,
			next.Note, next.URL, next.Category, next.Address, version, fv, lat, lng, manual); err != nil {
			return err
		}
		if changed["estimated_costs"] {
			if _, err := tx.Exec(ctx, `DELETE FROM itinerary.place_estimated_costs WHERE place_id = $1`, in.PlaceID); err != nil {
				return err
			}
			if err := insertCosts(ctx, tx, in.PlaceID, next.Costs); err != nil {
				return err
			}
		}
		if err := changelog.Append(ctx, tx, tripID, "places", in.PlaceID, "upsert", &version); err != nil {
			return err
		}
		if changed["day_id"] {
			if err := publish(ctx, tx, tripID, "map.place.moved", a.MemberID, in.PlaceID,
				map[string]any{"name": next.Name, "from_day_id": cur.DayID, "to_day_id": next.DayID}); err != nil {
				return err
			}
		}
		var fieldsChanged []string
		for name := range changed {
			if name != "day_id" && name != "position" {
				fieldsChanged = append(fieldsChanged, name)
			}
		}
		if len(fieldsChanged) > 0 {
			slices.Sort(fieldsChanged)
			if err := publish(ctx, tx, tripID, "map.place.updated", a.MemberID, in.PlaceID, map[string]any{
				"name": next.Name, "day_id": next.DayID, "changed_fields": fieldsChanged,
				"before": map[string]any{"name": cur.Name, "planned_start_time": cur.PlannedStartTime},
				"after":  map[string]any{"name": next.Name, "planned_start_time": next.Start}}); err != nil {
				return err
			}
		}
		out, err = place(ctx, tx, in.PlaceID)
		return err
	})
	return out, err
}

// changedFields names the API fields (places.field_versions keys) whose value differs.
func changedFields(a, b placeData) map[string]bool {
	out := map[string]bool{}
	for name, same := range map[string]bool{
		"day_id":               eqUUID(a.DayID, b.DayID),
		"position":             a.Position == b.Position,
		"name":                 a.Name == b.Name,
		"kind":                 a.Kind == b.Kind,
		"planned_start_time":   eqPtr(a.Start, b.Start),
		"planned_duration_min": eqPtr(a.Duration, b.Duration),
		"estimated_costs":      eqCosts(a.Costs, b.Costs),
		"note":                 eqPtr(a.Note, b.Note),
		"url":                  eqPtr(a.URL, b.URL),
		"category":             a.Category == b.Category,
		"address":              eqPtr(a.Address, b.Address),
		"location":             eqPtr(a.Location, b.Location),
	} {
		if !same {
			out[name] = true
		}
	}
	return out
}

// fieldVersion is the version at which the field last changed; 1 (created) when it never changed.
func fieldVersion(p Place, name string) int {
	if v, ok := p.fieldVersions[name]; ok {
		return v
	}
	return 1
}

// setRequired applies a PATCH field that cannot be null.
func setRequired[T any](f fields, name string, o trip.Opt[T], dst *T) {
	switch {
	case !o.Set:
	case o.Val == nil:
		f[name] = "cannot be null"
	default:
		*dst = *o.Val
	}
}

// DeletePlace soft-deletes (FR-SYNC-04): version mismatch → 409 with details.current, nothing deleted.
// Deleting an already deleted place succeeds (outbox replay).
func (s *Service) DeletePlace(ctx context.Context, actor auth.Actor, in DeletePlaceInput) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		tripID, err := tripOf(ctx, tx, in.PlaceID)
		if err != nil {
			return err
		}
		a, err := s.trips.AssertAccess(ctx, tx, actor, tripID, "wishlist.edit_own")
		if err != nil {
			return err
		}
		cur, err := place(ctx, tx, in.PlaceID)
		if err != nil || cur.DeletedAt != nil {
			return err
		}
		if (cur.DayID != nil || cur.Kind == "budget_item" || cur.CreatedByMemberID != a.MemberID) && a.Role != "owner" {
			return errForbidden
		}
		if a.Status == "settling" {
			return errLocked
		}
		if in.Version != cur.Version {
			return conflict(cur)
		}
		var version int
		if err := tx.QueryRow(ctx, `UPDATE itinerary.places SET deleted_at = now(), updated_at = now(), version = version + 1
			WHERE id = $1 RETURNING version`, in.PlaceID).Scan(&version); err != nil {
			return err
		}
		if err := publish(ctx, tx, tripID, "map.place.deleted", a.MemberID, in.PlaceID,
			map[string]any{"name": cur.Name, "day_id": cur.DayID}); err != nil {
			return err
		}
		return changelog.Append(ctx, tx, tripID, "places", in.PlaceID, "delete", &version)
	})
}

// VotePlace / UnvotePlace: the caller's own "Muốn đi" on a Wishlist place (FR-MAP-11). Idempotent, no
// version: already on / already off → 204 with no change. A place in a day → 409 INVALID_TRANSITION;
// settling → 409 TRIP_LOCKED. created_at = X-Client-At, never in the future (FR-HIS-07).
func (s *Service) VotePlace(ctx context.Context, actor auth.Actor, in PlaceRef) error {
	return s.vote(ctx, actor, in, true)
}

func (s *Service) UnvotePlace(ctx context.Context, actor auth.Actor, in PlaceRef) error {
	return s.vote(ctx, actor, in, false)
}

func (s *Service) vote(ctx context.Context, actor auth.Actor, in PlaceRef, on bool) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		tripID, err := tripOf(ctx, tx, in.PlaceID)
		if err != nil {
			return err
		}
		a, err := s.trips.AssertAccess(ctx, tx, actor, tripID, "wishlist.vote")
		if err != nil {
			return err
		}
		if a.Status == "settling" {
			return errLocked
		}
		cur, err := place(ctx, tx, in.PlaceID)
		if err != nil {
			return err
		}
		if cur.DeletedAt != nil {
			return errPlace
		}
		if cur.DayID != nil {
			return errNotInWish
		}
		q, args := `DELETE FROM itinerary.place_votes WHERE place_id = $1 AND member_id = $2`, []any{in.PlaceID, a.MemberID}
		if on {
			q = `INSERT INTO itinerary.place_votes (place_id, member_id, created_at) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`
			args = append(args, clientAt(in.ClientAt))
		}
		tag, err := tx.Exec(ctx, q, args...)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return changelog.Append(ctx, tx, tripID, "place_votes", in.PlaceID, "upsert", nil)
	})
}

// clientAt: the user's time of the action, never later than the server's (FR-HIS-07).
func clientAt(t *time.Time) time.Time {
	now := time.Now()
	if t == nil || t.After(now) {
		return now
	}
	return *t
}

func ptr[T any](v T) *T { return &v }

func publish(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, typ string, actor, entity uuid.UUID, data map[string]any) error {
	return events.Publish(ctx, tx, events.Event{Type: typ, TripID: tripID, ActorMemberID: &actor, EntityID: entity, Data: data})
}
