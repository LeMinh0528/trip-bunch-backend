// Package itinerary is the Itinerary domain (Domain Requirements §3, no check-in in 1.0.0):
// trip days, places (incl. Wishlist and budget items), "Muốn đi" votes, estimated budget.
//
// Every write runs trip.Service.AssertAccess first in its transaction, bumps version and appends a
// change_log row (BACKEND §3). Places and votes are offline-capable: create is idempotent on the client id
// (FR-SYNC-20), PATCH merges per field (BR-MAP-02, places.field_versions), votes are idempotent PUT / DELETE.
// Queries are inline pgx until sqlc lands (BACKEND §1); request types mirror the openapi schemas.
package itinerary

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/changelog"
	"tripbunch/backend/internal/platform/db"
	"tripbunch/backend/internal/platform/money"
	"tripbunch/backend/internal/trip"
)

type Service struct {
	pool  *pgxpool.Pool
	trips *trip.Service // AssertAccess, lock state, members, fx rates
}

func NewService(pool *pgxpool.Pool, trips *trip.Service) *Service {
	return &Service{pool: pool, trips: trips}
}

// Response types (openapi schemas).
type (
	Itinerary struct {
		Days   []TripDay    `json:"days"`
		Places []Place      `json:"places"`
		Votes  []PlaceVotes `json:"votes"`
	}
	TripDay struct {
		ID      uuid.UUID `json:"id"`
		TripID  uuid.UUID `json:"trip_id"`
		Date    string    `json:"date"`
		Note    *string   `json:"note"`
		Version int       `json:"version"`
	}
	Place struct {
		ID                 uuid.UUID       `json:"id"`
		TripID             uuid.UUID       `json:"trip_id"`
		DayID              *uuid.UUID      `json:"day_id"`
		Position           string          `json:"position"`
		Name               string          `json:"name"`
		Kind               string          `json:"kind"`
		PlannedStartTime   *string         `json:"planned_start_time"`
		PlannedDurationMin *int            `json:"planned_duration_min"`
		EstimatedCosts     []EstimatedCost `json:"estimated_costs"`
		Note               *string         `json:"note"`
		URL                *string         `json:"url"`
		Category           string          `json:"category"`
		Address            *string         `json:"address"`
		Location           *LatLng         `json:"location"` // from the address on the device, or a pin (FR-MAP-30, proposed)
		FromWishlist       bool            `json:"from_wishlist"`
		CreatedByMemberID  uuid.UUID       `json:"created_by_member_id"`
		CreatedAt          time.Time       `json:"created_at"`
		UpdatedAt          time.Time       `json:"updated_at"`
		DeletedAt          *time.Time      `json:"deleted_at"`
		Version            int             `json:"version"`

		fieldVersions map[string]int // places.field_versions (BR-MAP-02), not in the API
	}
	LatLng struct {
		Lat    float64 `json:"lat"`
		Lng    float64 `json:"lng"`
		Manual bool    `json:"manual"` // pin placed by hand: the address no longer re-geocodes it (SCR-007)
	}
	EstimatedCost struct {
		Label    *string `json:"label,omitempty"` // absent for budget_item (FR-MAP-20)
		Amount   int64   `json:"amount"`
		Currency string  `json:"currency"`
		Type     string  `json:"type"`
	}
	PlaceVotes struct {
		PlaceID   uuid.UUID   `json:"place_id"`
		MemberIDs []uuid.UUID `json:"member_ids"`
		Votes     []Vote      `json:"votes"`
	}
	Vote struct {
		MemberID  uuid.UUID `json:"member_id"`
		CreatedAt time.Time `json:"created_at"`
	}
	TripBudget struct {
		Currency            string      `json:"currency"`
		Total               int64       `json:"total"`
		UsesReferenceRate   bool        `json:"uses_reference_rate"`
		Days                []BudgetDay `json:"days"`
		MissingRatePlaceIDs []uuid.UUID `json:"missing_rate_place_ids"`
	}
	BudgetDay struct {
		DayID             uuid.UUID `json:"day_id"`
		Date              string    `json:"date"`
		Amount            int64     `json:"amount"`
		UsesReferenceRate bool      `json:"uses_reference_rate"`
	}
)

// Path-only inputs.
type (
	TripRef  struct{ TripID uuid.UUID }
	PlaceRef struct {
		PlaceID  uuid.UUID
		ClientAt *time.Time // X-Client-At: when the user tapped (vote created_at)
	}
)

// Inputs: openapi request body / query of the same operation.
type (
	UpdateDayInput struct { // TripDayUpdate
		TripID  uuid.UUID        `json:"-"`
		DayID   uuid.UUID        `json:"-"`
		Version int              `json:"version"`
		Note    trip.Opt[string] `json:"note"`
	}
	CreatePlaceInput struct { // PlaceCreate
		TripID             uuid.UUID       `json:"-"`
		ID                 uuid.UUID       `json:"id"`
		DayID              *uuid.UUID      `json:"day_id"`
		Position           string          `json:"position"`
		Name               string          `json:"name"`
		Kind               string          `json:"kind"`
		PlannedStartTime   *string         `json:"planned_start_time"`
		PlannedDurationMin *int            `json:"planned_duration_min"`
		EstimatedCosts     []EstimatedCost `json:"estimated_costs"`
		Note               *string         `json:"note"`
		URL                *string         `json:"url"`
		Category           string          `json:"category"`
		Address            *string         `json:"address"`
		Location           *LatLng         `json:"location"`
	}
	UpdatePlaceInput struct { // PlaceUpdate: only the changed fields + the client's version
		PlaceID            uuid.UUID                 `json:"-"`
		Version            int                       `json:"version"`
		DayID              trip.Opt[uuid.UUID]       `json:"day_id"`
		Position           trip.Opt[string]          `json:"position"`
		Name               trip.Opt[string]          `json:"name"`
		Kind               trip.Opt[string]          `json:"kind"`
		PlannedStartTime   trip.Opt[string]          `json:"planned_start_time"`
		PlannedDurationMin trip.Opt[int]             `json:"planned_duration_min"`
		EstimatedCosts     trip.Opt[[]EstimatedCost] `json:"estimated_costs"`
		Note               trip.Opt[string]          `json:"note"`
		URL                trip.Opt[string]          `json:"url"`
		Category           trip.Opt[string]          `json:"category"`
		Address            trip.Opt[string]          `json:"address"`
		Location           trip.Opt[LatLng]          `json:"location"`
	}
	DeletePlaceInput struct { // ?version
		PlaceID uuid.UUID
		Version int
	}
)

var (
	errLocked     = apperr.New(apperr.TripLocked, "itinerary is read-only in the trip's current state")
	errForbidden  = apperr.New(apperr.ForbiddenRole, "only the Owner can do this")
	errPlace      = apperr.New(apperr.NotFound, "place not found")
	errDay        = apperr.New(apperr.NotFound, "day not found")
	errNotInWish  = apperr.New(apperr.InvalidTransition, `"Muốn đi" only applies to Wishlist places`)
	errAddDayDate = apperr.New(apperr.InvalidTransition, "a day can be added only to a trip with a start date and no end date")
)

func conflict(current any) error {
	return &apperr.Error{Code: apperr.VersionConflict, Message: "changed on the server", Details: map[string]any{"current": current}}
}

// ── Reads ──

func (s *Service) GetItinerary(ctx context.Context, actor auth.Actor, in TripRef) (Itinerary, error) {
	var out Itinerary
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := s.trips.AssertCan(ctx, tx, actor, in.TripID, "trip.view"); err != nil {
			return err
		}
		var err error
		if out.Days, err = days(ctx, tx, `trip_id = $1`, in.TripID); err != nil {
			return err
		}
		if out.Places, err = places(ctx, tx, `p.trip_id = $1 AND p.deleted_at IS NULL`, in.TripID); err != nil {
			return err
		}
		out.Votes, err = votes(ctx, tx, `p.trip_id = $1 AND p.deleted_at IS NULL`, in.TripID)
		return err
	})
	return out, err
}

func days(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]TripDay, error) {
	rows, _ := tx.Query(ctx, `SELECT id, trip_id, date::text, note, version FROM itinerary.trip_days WHERE `+where+` ORDER BY date`, args...)
	ds, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (TripDay, error) {
		var d TripDay
		return d, r.Scan(&d.ID, &d.TripID, &d.Date, &d.Note, &d.Version)
	})
	if ds == nil {
		ds = []TripDay{}
	}
	return ds, err
}

const placeCols = `p.id, p.trip_id, p.day_id, p.position, p.name, p.kind, to_char(p.planned_start_time, 'HH24:MI'),
	p.planned_duration_min, p.note, p.url, p.category, p.address, p.from_wishlist, p.created_by_member_id,
	p.created_at, p.updated_at, p.deleted_at, p.version, p.field_versions, p.lat, p.lng, p.location_manual`

// places loads places (table alias p) with their estimated costs, ordered by day then position.
func places(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]Place, error) {
	rows, _ := tx.Query(ctx, `SELECT `+placeCols+` FROM itinerary.places p WHERE `+where+
		` ORDER BY p.day_id NULLS FIRST, p.position, p.id`, args...)
	ps, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Place, error) {
		var p Place
		var lat, lng *float64
		var manual bool
		err := r.Scan(&p.ID, &p.TripID, &p.DayID, &p.Position, &p.Name, &p.Kind, &p.PlannedStartTime,
			&p.PlannedDurationMin, &p.Note, &p.URL, &p.Category, &p.Address, &p.FromWishlist, &p.CreatedByMemberID,
			&p.CreatedAt, &p.UpdatedAt, &p.DeletedAt, &p.Version, &p.fieldVersions, &lat, &lng, &manual)
		if lat != nil && lng != nil {
			p.Location = &LatLng{*lat, *lng, manual}
		}
		return p, err
	})
	if err != nil || len(ps) == 0 {
		return []Place{}, err
	}
	ids := make([]uuid.UUID, len(ps))
	byID := make(map[uuid.UUID]*Place, len(ps))
	for i := range ps {
		ids[i] = ps[i].ID
		ps[i].EstimatedCosts = []EstimatedCost{}
		byID[ps[i].ID] = &ps[i]
	}
	rows, _ = tx.Query(ctx, `SELECT place_id, label, amount, currency, type FROM itinerary.place_estimated_costs
		WHERE place_id = ANY($1) ORDER BY place_id, position`, ids)
	var id uuid.UUID
	var c EstimatedCost
	_, err = pgx.ForEachRow(rows, []any{&id, &c.Label, &c.Amount, &c.Currency, &c.Type}, func() error {
		p := byID[id]
		p.EstimatedCosts = append(p.EstimatedCosts, c)
		return nil
	})
	return ps, err
}

func place(ctx context.Context, tx pgx.Tx, id uuid.UUID) (Place, error) {
	ps, err := places(ctx, tx, `p.id = $1`, id)
	if err != nil {
		return Place{}, err
	}
	if len(ps) == 0 {
		return Place{}, errPlace
	}
	return ps[0], nil
}

// votes groups the "Muốn đi" rows of the matching places (alias p), newest first (SCR-029 FR-12).
func votes(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]PlaceVotes, error) {
	rows, _ := tx.Query(ctx, `SELECT v.place_id, v.member_id, v.created_at FROM itinerary.place_votes v
		JOIN itinerary.places p ON p.id = v.place_id WHERE `+where+`
		ORDER BY v.place_id, v.created_at DESC, v.member_id`, args...)
	out := []PlaceVotes{}
	var placeID, memberID uuid.UUID
	var at time.Time
	_, err := pgx.ForEachRow(rows, []any{&placeID, &memberID, &at}, func() error {
		if len(out) == 0 || out[len(out)-1].PlaceID != placeID {
			out = append(out, PlaceVotes{PlaceID: placeID, MemberIDs: []uuid.UUID{}, Votes: []Vote{}})
		}
		pv := &out[len(out)-1]
		pv.MemberIDs = append(pv.MemberIDs, memberID)
		pv.Votes = append(pv.Votes, Vote{memberID, at})
		return nil
	})
	return out, err
}

// ── Days ──

// AddDay: Owner adds the day after the last one, only on a trip with start_date and no end_date (FR-MAP-01).
func (s *Service) AddDay(ctx context.Context, actor auth.Actor, in TripRef) (TripDay, error) {
	var out TripDay
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.trips.AssertAccess(ctx, tx, actor, in.TripID, "itinerary.edit")
		if err != nil {
			return err
		}
		if a.Status == "settling" {
			return errLocked
		}
		if a.StartDate == nil || a.EndDate != nil {
			return errAddDayDate
		}
		out = TripDay{ID: uuid.Must(uuid.NewV7()), TripID: in.TripID, Version: 1}
		if err := tx.QueryRow(ctx, `
			INSERT INTO itinerary.trip_days (id, trip_id, date)
			SELECT $1, $2, COALESCE(max(date) + 1, $3::date) FROM itinerary.trip_days WHERE trip_id = $2
			RETURNING date::text`, out.ID, in.TripID, *a.StartDate).Scan(&out.Date); err != nil {
			return err
		}
		return changelog.Append(ctx, tx, in.TripID, "trip_days", out.ID, "upsert", &out.Version)
	})
	return out, err
}

// UpdateDay: Owner edits the day note (FR-MAP-02); allowed while settling (BR-MAP-01). One field, so a
// version mismatch is a conflict.
func (s *Service) UpdateDay(ctx context.Context, actor auth.Actor, in UpdateDayInput) (TripDay, error) {
	var out TripDay
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		// AssertCan locks the trip row: every itinerary write of the trip is serialized there, so day and
		// place rows need no own lock.
		if _, err := s.trips.AssertCan(ctx, tx, actor, in.TripID, "itinerary.edit"); err != nil {
			return err
		}
		ds, err := days(ctx, tx, `id = $1 AND trip_id = $2`, in.DayID, in.TripID)
		if err != nil {
			return err
		}
		if len(ds) == 0 {
			return errDay
		}
		out = ds[0]
		if in.Version != out.Version {
			return conflict(out)
		}
		if !in.Note.Set {
			return nil
		}
		f := fields{}
		note := f.optText("note", in.Note.Val, 2000)
		if err := f.err(); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `UPDATE itinerary.trip_days SET note = $2, updated_at = now(), version = version + 1
			WHERE id = $1 RETURNING note, version`, in.DayID, note).Scan(&out.Note, &out.Version); err != nil {
			return err
		}
		return changelog.Append(ctx, tx, in.TripID, "trip_days", in.DayID, "upsert", &out.Version)
	})
	return out, err
}

// ── Validation (FR-MAP-04, FR-MAP-20, FR-MAP-22) ──

var (
	categories = []string{"food", "drinks", "coffee", "groceries", "stay", "flight", "coach", "transport", "rental",
		"fuel", "sight", "entertainment", "activity", "tour", "shopping", "gift", "spa", "health", "laundry",
		"telecom", "visa", "insurance", "tips", "fees", "other"}
	clockRe = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5][05]$`) // ClockTime, 5-minute steps
	urlRe   = regexp.MustCompile(`^https?://\S+$`)
)

type fields map[string]string

func (f fields) err() error {
	if len(f) == 0 {
		return nil
	}
	return apperr.Validation(f)
}

// optText trims an optional text; empty after trim becomes nil.
func (f fields) optText(name string, v *string, max int) *string {
	if v == nil {
		return nil
	}
	t := strings.TrimSpace(*v)
	if t == "" {
		return nil
	}
	if utf8.RuneCountInString(t) > max {
		f[name] = "too long"
	}
	return &t
}

// placeData is the editable state of a place; create and the merged PATCH result are validated alike.
type placeData struct {
	DayID    *uuid.UUID
	Position string
	Name     string
	Kind     string
	Start    *string
	Duration *int
	Costs    []EstimatedCost
	Note     *string
	URL      *string
	Category string
	Address  *string
	Location *LatLng
}

func dataOf(p Place) placeData {
	return placeData{p.DayID, p.Position, p.Name, p.Kind, p.PlannedStartTime, p.PlannedDurationMin, p.EstimatedCosts,
		p.Note, p.URL, p.Category, p.Address, p.Location}
}

// normalize trims texts and applies the budget_item rule category = other (FR-MAP-22), then validates.
func (d *placeData) normalize(f fields) {
	d.Name = strings.TrimSpace(d.Name)
	if n := utf8.RuneCountInString(d.Name); n == 0 || n > 200 {
		f["name"] = "must be 1-200 characters"
	}
	if d.Position == "" || len(d.Position) > 64 {
		f["position"] = "must be 1-64 characters"
	}
	switch d.Kind {
	case "place":
	case "budget_item":
		d.Category = "other"
	default:
		f["kind"] = "must be place or budget_item"
	}
	if !slices.Contains(categories, d.Category) {
		f["category"] = "unknown category"
	}
	if d.Start != nil && !clockRe.MatchString(*d.Start) {
		f["planned_start_time"] = "must be HH:MM in 5-minute steps"
	}
	if d.Duration != nil && (*d.Duration < 15 || *d.Duration > 1440 || *d.Duration%15 != 0) {
		f["planned_duration_min"] = "must be 15-1440 in 15-minute steps"
	}
	d.Note = f.optText("note", d.Note, 2000)
	d.Address = f.optText("address", d.Address, 200)
	if d.URL = f.optText("url", d.URL, 2000); d.URL != nil && !urlRe.MatchString(*d.URL) {
		f["url"] = "must be an http or https link"
	}
	if l := d.Location; l != nil && (l.Lat < -90 || l.Lat > 90 || l.Lng < -180 || l.Lng > 180) {
		f["location"] = "lat must be -90..90 and lng -180..180"
	}
	if d.Costs == nil {
		d.Costs = []EstimatedCost{}
	}
	if len(d.Costs) > 20 {
		f["estimated_costs"] = "at most 20 items"
	}
	if d.Kind == "budget_item" && len(d.Costs) != 1 {
		f["estimated_costs"] = "a budget item has exactly one cost"
	}
	for i := range d.Costs {
		c := &d.Costs[i]
		if d.Kind == "budget_item" {
			if c.Label != nil {
				f["estimated_costs"] = "a budget item cost has no label"
			}
		} else if c.Label = f.optText("estimated_costs", c.Label, 100); c.Label == nil {
			f["estimated_costs"] = "every cost needs a label of 1-100 characters"
		}
		if c.Amount <= 0 {
			f["estimated_costs"] = "amount must be > 0"
		}
		if _, ok := money.Exponent(c.Currency); !ok {
			f["estimated_costs"] = "unknown currency " + c.Currency
		}
		if c.Type != "total" && c.Type != "per_person" {
			f["estimated_costs"] = "type must be total or per_person"
		}
	}
}

func (d placeData) equal(o placeData) bool {
	return eqUUID(d.DayID, o.DayID) && d.Position == o.Position && d.Name == o.Name && d.Kind == o.Kind &&
		eqPtr(d.Start, o.Start) && eqPtr(d.Duration, o.Duration) && eqCosts(d.Costs, o.Costs) &&
		eqPtr(d.Note, o.Note) && eqPtr(d.URL, o.URL) && d.Category == o.Category && eqPtr(d.Address, o.Address) &&
		eqPtr(d.Location, o.Location)
}

// latLng splits a location into the lat / lng / location_manual columns (null, null, false when unset).
func latLng(l *LatLng) (lat, lng *float64, manual bool) {
	if l == nil {
		return nil, nil, false
	}
	return &l.Lat, &l.Lng, l.Manual
}

func eqPtr[T comparable](a, b *T) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

func eqUUID(a, b *uuid.UUID) bool { return eqPtr(a, b) }

func eqCosts(a, b []EstimatedCost) bool {
	return slices.EqualFunc(a, b, func(x, y EstimatedCost) bool {
		return eqPtr(x.Label, y.Label) && x.Amount == y.Amount && x.Currency == y.Currency && x.Type == y.Type
	})
}

// checkDay: day_id must be a day of this trip.
func checkDay(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, dayID *uuid.UUID) error {
	if dayID == nil {
		return nil
	}
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM itinerary.trip_days WHERE id = $1 AND trip_id = $2)`,
		*dayID, tripID).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return apperr.Validation(map[string]string{"day_id": "not a day of this trip"})
	}
	return nil
}

// tripOf returns the trip of a place, read before AssertAccess (which locks the trip row and so serializes
// every write of the trip's places).
func tripOf(ctx context.Context, tx pgx.Tx, placeID uuid.UUID) (uuid.UUID, error) {
	var tripID uuid.UUID
	err := tx.QueryRow(ctx, `SELECT trip_id FROM itinerary.places WHERE id = $1`, placeID).Scan(&tripID)
	if errors.Is(err, pgx.ErrNoRows) {
		return tripID, errPlace
	}
	return tripID, err
}
