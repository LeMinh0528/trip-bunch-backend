// Package history is the History domain (Domain Requirements §12): an append-only activity log written by the
// River worker from domain events (Worker, events.Event) and read by GET /trips/{id}/history.
package history

import (
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/db"
	"tripbunch/backend/internal/platform/events"
	"tripbunch/backend/internal/trip"
)

type Service struct {
	pool  *pgxpool.Pool
	trips *trip.Service // AssertCan
}

func NewService(pool *pgxpool.Pool, trips *trip.Service) *Service {
	return &Service{pool: pool, trips: trips}
}

// Response types (openapi schemas).
type (
	HistoryPage struct {
		Items      []HistoryEntry `json:"items"`
		NextCursor *string        `json:"next_cursor"`
	}
	HistoryEntry struct {
		EventID       uuid.UUID      `json:"event_id"`
		TripID        uuid.UUID      `json:"trip_id"`
		Category      string         `json:"category"`
		Type          string         `json:"type"`
		ActorMemberID *uuid.UUID     `json:"actor_member_id"`
		EntityID      uuid.UUID      `json:"entity_id"`
		Data          map[string]any `json:"data"`
		OccurredAt    time.Time      `json:"occurred_at"`
	}
)

// ListInput: TripID + ?category&member&cursor&limit.
type ListInput struct {
	TripID   uuid.UUID
	Category string
	Member   *uuid.UUID
	Cursor   string
	Limit    int
}

var categories = []string{"expense", "settlement", "trip", "member", "itinerary", "wishlist", "prep"}

// List: newest occurred_at first (FR-HIS-01/04), any trip state and archived (FR-HIS-09), every active member
// (FR-HIS-03). Limit 1–200, default 50.
// ponytail: offset cursor like the other lists; switch to (occurred_at, event_id) keyset if pages get deep.
func (s *Service) List(ctx context.Context, actor auth.Actor, in ListInput) (HistoryPage, error) {
	out := HistoryPage{Items: []HistoryEntry{}}
	f := map[string]string{}
	if in.Category != "" && !slices.Contains(categories, in.Category) {
		f["category"] = "unknown value"
	}
	if in.Limit == 0 {
		in.Limit = 50
	}
	if in.Limit < 1 || in.Limit > 200 {
		f["limit"] = "must be 1-200"
	}
	offset, err := strconv.Atoi(in.Cursor)
	if in.Cursor != "" && (err != nil || offset < 0) {
		f["cursor"] = "invalid cursor"
	}
	if len(f) > 0 {
		return out, apperr.Validation(f)
	}
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := s.trips.AssertCan(ctx, tx, actor, in.TripID, "trip.view"); err != nil {
			return err
		}
		rows, _ := tx.Query(ctx, `SELECT event_id, trip_id, category, type, actor_member_id, entity_id, data, occurred_at
			FROM history.history_entries
			WHERE trip_id = $1 AND ($2 = '' OR category = $2) AND ($3::uuid IS NULL OR actor_member_id = $3)
			ORDER BY occurred_at DESC, event_id DESC LIMIT $4 OFFSET $5`, in.TripID, in.Category, in.Member, in.Limit+1, offset)
		items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (HistoryEntry, error) {
			var h HistoryEntry
			return h, r.Scan(&h.EventID, &h.TripID, &h.Category, &h.Type, &h.ActorMemberID, &h.EntityID, &h.Data, &h.OccurredAt)
		})
		if err != nil {
			return err
		}
		if len(items) > in.Limit {
			items = items[:in.Limit]
			next := strconv.Itoa(offset + in.Limit)
			out.NextCursor = &next
		}
		out.Items = append(out.Items, items...)
		return nil
	})
	return out, err
}

// Worker is the River worker of events.Event: it writes the history entry of the event (BR-HIS-02).
type Worker struct {
	river.WorkerDefaults[events.Event]
	S *Service
}

func (w *Worker) Work(ctx context.Context, job *river.Job[events.Event]) error {
	return w.S.Record(ctx, job.Args)
}

// Record writes the entry of one event per Domain Requirements §12.2; events History does not show are
// skipped. Idempotent on event_id (AC-HIS-05). trip.member.merged also moves the placeholder's entries to the
// real member (BR-HIS-03).
func (s *Service) Record(ctx context.Context, e events.Event) error {
	category, typ := classify(e)
	if category == "" {
		return nil
	}
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO history.history_entries
				(event_id, trip_id, category, type, actor_member_id, entity_id, data, occurred_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8) ON CONFLICT (event_id) DO NOTHING`,
			e.EventID, e.TripID, category, typ, e.ActorMemberID, e.EntityID, e.Data, e.OccurredAt); err != nil {
			return err
		}
		if e.Type == "trip.member.merged" {
			_, err := tx.Exec(ctx, `UPDATE history.history_entries SET actor_member_id = $3
				WHERE trip_id = $1 AND actor_member_id = $2`, e.TripID, e.EntityID, e.Data["to_member_id"])
			return err
		}
		return nil
	})
}

// sources maps event type → history category and type (Domain Requirements §12.2). Place events depend on the
// day before / after, see classify.
var sources = map[string][2]string{
	"expense.expense.created":       {"expense", "expense.created"},
	"expense.expense.updated":       {"expense", "expense.updated"},
	"expense.expense.deleted":       {"expense", "expense.deleted"},
	"settlement.settlement.paid":    {"settlement", "settlement.paid"},
	"settlement.settlement.unpaid":  {"settlement", "settlement.unpaid"},
	"settlement.plan.created":       {"settlement", "settlement.plan_created"},
	"settlement.plan.all_paid":      {"settlement", "settlement.all_paid"},
	"trip.trip.status_changed":      {"trip", "trip.status_changed"},
	"trip.trip.updated":             {"trip", "trip.updated"},
	"trip.trip.archived":            {"trip", "trip.archived"},
	"trip.trip.unarchived":          {"trip", "trip.unarchived"},
	"trip.trip.deleted":             {"trip", "trip.deleted"},
	"trip.member.joined":            {"member", "member.joined"},
	"trip.member.claimed":           {"member", "member.claimed"},
	"trip.member.placeholder_added": {"member", "member.placeholder_added"},
	"trip.member.removed":           {"member", "member.removed"},
	"trip.member.left":              {"member", "member.left"},
	"trip.member.unassigned":        {"member", "member.unassigned"},
	"trip.member.merged":            {"member", "member.merged"},
	"trip.member.owner_transferred": {"member", "member.owner_transferred"},
	"prep.item.created":             {"prep", "prep.created"},
	"prep.item.assigned":            {"prep", "prep.assigned"},
	"prep.item.done":                {"prep", "prep.done"},
	"prep.item.undone":              {"prep", "prep.undone"},
	"prep.item.deleted":             {"prep", "prep.deleted"},
}

func classify(e events.Event) (string, string) {
	if c, ok := sources[e.Type]; ok {
		return c[0], c[1]
	}
	onDay := func(k string) bool { v, ok := e.Data[k]; return ok && v != nil }
	switch e.Type {
	case "map.place.created":
		if onDay("day_id") {
			return "itinerary", "place.created"
		}
		return "wishlist", "wishlist.added"
	case "map.place.updated":
		if onDay("day_id") {
			return "itinerary", "place.updated"
		}
		return "wishlist", "wishlist.updated"
	case "map.place.deleted":
		if onDay("day_id") {
			return "itinerary", "place.deleted"
		}
		return "wishlist", "wishlist.deleted"
	case "map.place.moved":
		switch from, to := onDay("from_day_id"), onDay("to_day_id"); {
		case from && to:
			return "itinerary", "place.moved"
		case to:
			return "wishlist", "wishlist.scheduled"
		case from:
			return "wishlist", "wishlist.unscheduled"
		}
	}
	return "", ""
}
