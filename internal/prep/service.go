// Package prep is the trip's shared "Chuẩn bị" list (SCR-036, PDS C9): tasks and shared items, each with at
// most one assignee. Every write runs trip.AssertAccess("prep.edit") first (archived → 409 TRIP_LOCKED), bumps
// version and appends a change_log row (entity prep_items) in the same transaction.
//
// Offline-capable like places: create is idempotent on the client id (FR-SYNC-20); edits, done and assignee
// are last-write-wins (SCR-036 §2), except claiming an item someone active already holds → 409
// VERSION_CONFLICT with details.current. Queries are inline pgx until sqlc lands (BACKEND §1).
package prep

import (
	"context"
	"errors"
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
	"tripbunch/backend/internal/platform/events"
	"tripbunch/backend/internal/trip"
)

// MaxItems per trip, done ones included (SRS-SCR-036-FR-07).
const MaxItems = 300

type Service struct {
	pool  *pgxpool.Pool
	trips *trip.Service // AssertAccess
}

func NewService(pool *pgxpool.Pool, trips *trip.Service) *Service {
	return &Service{pool: pool, trips: trips}
}

// PrepItem: openapi schema of the same name. assignee_member_id is null when the assignee has left the trip.
type PrepItem struct {
	ID                uuid.UUID  `json:"id"`
	TripID            uuid.UUID  `json:"trip_id"`
	Kind              string     `json:"kind"`
	Title             string     `json:"title"`
	Note              *string    `json:"note"`
	AssigneeMemberID  *uuid.UUID `json:"assignee_member_id"`
	DueDate           *string    `json:"due_date"`
	DoneAt            *time.Time `json:"done_at"`
	DoneByMemberID    *uuid.UUID `json:"done_by_member_id"`
	CreatedByMemberID uuid.UUID  `json:"created_by_member_id"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
	DeletedAt         *time.Time `json:"deleted_at"`
	Version           int        `json:"version"`
}

// Inputs: openapi request body of the same operation.
type (
	CreateInput struct { // PrepItemCreate
		TripID           uuid.UUID  `json:"-"`
		ID               uuid.UUID  `json:"id"`
		Kind             string     `json:"kind"`
		Title            string     `json:"title"`
		Note             *string    `json:"note"`
		AssigneeMemberID *uuid.UUID `json:"assignee_member_id"`
		DueDate          *string    `json:"due_date"`
	}
	UpdateInput struct { // PrepItemUpdate: only the changed fields
		ItemID  uuid.UUID        `json:"-"`
		Kind    trip.Opt[string] `json:"kind"`
		Title   trip.Opt[string] `json:"title"`
		Note    trip.Opt[string] `json:"note"`
		DueDate trip.Opt[string] `json:"due_date"`
	}
	AssignInput struct { // PrepAssignee
		ItemID   uuid.UUID  `json:"-"`
		MemberID *uuid.UUID `json:"member_id"`
	}
	ItemRef struct {
		ItemID   uuid.UUID
		ClientAt *time.Time // X-Client-At: when the user ticked (done_at)
	}
)

var (
	errItem      = apperr.New(apperr.NotFound, "prep item not found")
	errForbidden = apperr.New(apperr.ForbiddenRole, "only the Owner or the item's creator can do this")
	errAssign    = apperr.New(apperr.ForbiddenRole, "only the Owner can assign someone else")
)

func conflict(current PrepItem) error {
	return &apperr.Error{Code: apperr.VersionConflict, Message: "someone else already took this item", Details: map[string]any{"current": current}}
}

// ── Reads ──

const cols = `i.id, i.trip_id, i.kind, i.title, i.note,
	CASE WHEN am.left_at IS NULL THEN i.assignee_member_id END, i.due_date::text, i.done_at, i.done_by_member_id,
	i.created_by_member_id, i.created_at, i.updated_at, i.deleted_at, i.version`

func items(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]PrepItem, error) {
	rows, _ := tx.Query(ctx, `SELECT `+cols+` FROM prep.prep_items i
		LEFT JOIN trip.trip_members am ON am.id = i.assignee_member_id
		WHERE `+where+` ORDER BY i.created_at, i.id`, args...)
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (PrepItem, error) {
		var p PrepItem
		return p, r.Scan(&p.ID, &p.TripID, &p.Kind, &p.Title, &p.Note, &p.AssigneeMemberID, &p.DueDate, &p.DoneAt,
			&p.DoneByMemberID, &p.CreatedByMemberID, &p.CreatedAt, &p.UpdatedAt, &p.DeletedAt, &p.Version)
	})
	if out == nil {
		out = []PrepItem{}
	}
	return out, err
}

func item(ctx context.Context, tx pgx.Tx, id uuid.UUID) (PrepItem, error) {
	ps, err := items(ctx, tx, `i.id = $1`, id)
	if err != nil {
		return PrepItem{}, err
	}
	if len(ps) == 0 {
		return PrepItem{}, errItem
	}
	return ps[0], nil
}

// SyncItems is the read-only view for delta pull / realtime (entity prep_items). ids nil = every live item of
// the trip (snapshot); with ids, deleted ones are included.
func (s *Service) SyncItems(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, ids []uuid.UUID) ([]PrepItem, error) {
	if ids == nil {
		return items(ctx, tx, `i.trip_id = $1 AND i.deleted_at IS NULL`, tripID)
	}
	return items(ctx, tx, `i.trip_id = $1 AND i.id = ANY($2)`, tripID, ids)
}

// ── Validation (SCR-036 §1.1, §2) ──

type data struct {
	Kind  string
	Title string
	Note  *string
	Due   *string
}

func (d *data) normalize() error {
	f := map[string]string{}
	d.Title = strings.TrimSpace(d.Title)
	if n := utf8.RuneCountInString(d.Title); n == 0 || n > 80 {
		f["title"] = "must be 1-80 characters"
	}
	if d.Kind != "task" && d.Kind != "item" {
		f["kind"] = "must be task or item"
	}
	if d.Note != nil {
		t := strings.TrimSpace(*d.Note)
		switch {
		case t == "":
			d.Note = nil
		case utf8.RuneCountInString(t) > 300:
			f["note"] = "at most 300 characters"
		default:
			d.Note = &t
		}
	}
	if d.Kind == "item" {
		d.Due = nil // shared items have no due date
	}
	if d.Due != nil {
		if _, err := time.Parse(time.DateOnly, *d.Due); err != nil {
			f["due_date"] = "must be YYYY-MM-DD"
		}
	}
	if len(f) > 0 {
		return apperr.Validation(f)
	}
	return nil
}

func (d data) equal(p PrepItem) bool {
	return d.Kind == p.Kind && d.Title == p.Title && eq(d.Note, p.Note) && eq(d.Due, p.DueDate)
}

func eq[T comparable](a, b *T) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// activeMember: the member belongs to the trip and has not left.
func activeMember(ctx context.Context, tx pgx.Tx, tripID, memberID uuid.UUID) error {
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM trip.trip_members WHERE id = $1 AND trip_id = $2 AND left_at IS NULL)`,
		memberID, tripID).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return apperr.Validation(map[string]string{"member_id": "not an active member of this trip"})
	}
	return nil
}

// tripOf returns the trip of an item, read before AssertAccess (which locks the trip row and so serializes
// every write of the trip's items).
func tripOf(ctx context.Context, tx pgx.Tx, id uuid.UUID) (uuid.UUID, error) {
	var tripID uuid.UUID
	err := tx.QueryRow(ctx, `SELECT trip_id FROM prep.prep_items WHERE id = $1`, id).Scan(&tripID)
	if errors.Is(err, pgx.ErrNoRows) {
		return tripID, errItem
	}
	return tripID, err
}

// ── Writes ──

// Create adds an item (any active member). Idempotent on the client id: same id and content → the stored item,
// created = false; other content → 409 VERSION_CONFLICT. A Participant may only assign themself.
func (s *Service) Create(ctx context.Context, actor auth.Actor, in CreateInput) (out PrepItem, created bool, err error) {
	if in.Kind == "" {
		in.Kind = "task"
	}
	d := data{in.Kind, in.Title, in.Note, in.DueDate}
	if in.ID == uuid.Nil {
		return out, false, apperr.Validation(map[string]string{"id": "required"})
	}
	if err := d.normalize(); err != nil {
		return out, false, err
	}
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.trips.AssertAccess(ctx, tx, actor, in.TripID, "prep.edit")
		if err != nil {
			return err
		}
		existing, err := item(ctx, tx, in.ID)
		switch {
		case err == nil:
			if existing.TripID == in.TripID && existing.CreatedByMemberID == a.MemberID && existing.DeletedAt == nil && d.equal(existing) {
				out = existing
				return nil
			}
			return apperr.New(apperr.VersionConflict, "a different prep item already uses this id")
		case !errors.Is(err, errItem):
			return err
		}
		if in.AssigneeMemberID != nil {
			if *in.AssigneeMemberID != a.MemberID && a.Role != "owner" {
				return errAssign
			}
			if err := activeMember(ctx, tx, in.TripID, *in.AssigneeMemberID); err != nil {
				return err
			}
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM prep.prep_items WHERE trip_id = $1 AND deleted_at IS NULL`, in.TripID).Scan(&n); err != nil {
			return err
		}
		if n >= MaxItems {
			return apperr.Validation(map[string]string{"trip": "at most 300 prep items"})
		}
		if _, err := tx.Exec(ctx, `INSERT INTO prep.prep_items (id, trip_id, kind, title, note, assignee_member_id, due_date, created_by_member_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7::date, $8)`, in.ID, in.TripID, d.Kind, d.Title, d.Note, in.AssigneeMemberID, d.Due, a.MemberID); err != nil {
			return err
		}
		if err := s.wrote(ctx, tx, in.TripID, in.ID, 1, "prep.item.created", a.MemberID, map[string]any{"title": d.Title, "kind": d.Kind}); err != nil {
			return err
		}
		out, err = item(ctx, tx, in.ID)
		created = true
		return err
	})
	return out, created, err
}

// Update applies the sent fields, last write wins (any active member). Changing kind to item clears due_date.
func (s *Service) Update(ctx context.Context, actor auth.Actor, in UpdateInput) (PrepItem, error) {
	var out PrepItem
	err := s.write(ctx, actor, in.ItemID, func(tx pgx.Tx, a trip.Access, cur PrepItem) (bool, error) {
		d := data{cur.Kind, cur.Title, cur.Note, cur.DueDate}
		f := map[string]string{}
		if in.Kind.Set {
			if in.Kind.Val == nil {
				f["kind"] = "cannot be null"
			} else {
				d.Kind = *in.Kind.Val
			}
		}
		if in.Title.Set {
			if in.Title.Val == nil {
				f["title"] = "cannot be null"
			} else {
				d.Title = *in.Title.Val
			}
		}
		if in.Note.Set {
			d.Note = in.Note.Val
		}
		if in.DueDate.Set {
			d.Due = in.DueDate.Val
		}
		if len(f) > 0 {
			return false, apperr.Validation(f)
		}
		if err := d.normalize(); err != nil {
			return false, err
		}
		if d.equal(cur) {
			return false, nil
		}
		_, err := tx.Exec(ctx, `UPDATE prep.prep_items SET kind = $2, title = $3, note = $4, due_date = $5::date
			WHERE id = $1`, cur.ID, d.Kind, d.Title, d.Note, d.Due)
		return true, err
	}, &out, "", nil)
	return out, err
}

// SetDone / SetUndone tick an item (any active member); idempotent. done_at = X-Client-At, never in the future.
func (s *Service) SetDone(ctx context.Context, actor auth.Actor, in ItemRef) (PrepItem, error) {
	return s.done(ctx, actor, in, true)
}

func (s *Service) SetUndone(ctx context.Context, actor auth.Actor, in ItemRef) (PrepItem, error) {
	return s.done(ctx, actor, in, false)
}

func (s *Service) done(ctx context.Context, actor auth.Actor, in ItemRef, on bool) (PrepItem, error) {
	var out PrepItem
	typ := "prep.item.undone"
	if on {
		typ = "prep.item.done"
	}
	err := s.write(ctx, actor, in.ItemID, func(tx pgx.Tx, a trip.Access, cur PrepItem) (bool, error) {
		if (cur.DoneAt != nil) == on {
			return false, nil
		}
		var err error
		if on {
			_, err = tx.Exec(ctx, `UPDATE prep.prep_items SET done_at = $2, done_by_member_id = $3 WHERE id = $1`, cur.ID, clientAt(in.ClientAt), a.MemberID)
		} else {
			_, err = tx.Exec(ctx, `UPDATE prep.prep_items SET done_at = NULL, done_by_member_id = NULL WHERE id = $1`, cur.ID)
		}
		return true, err
	}, &out, typ, nil)
	return out, err
}

// Assign sets or clears the assignee. Owner: anyone active, or nobody. Participant: themself when the item is
// free (or its assignee left) — someone active holds it → 409 VERSION_CONFLICT with details.current; nobody
// only for their own item.
func (s *Service) Assign(ctx context.Context, actor auth.Actor, in AssignInput) (PrepItem, error) {
	var out PrepItem
	var to *uuid.UUID
	err := s.write(ctx, actor, in.ItemID, func(tx pgx.Tx, a trip.Access, cur PrepItem) (bool, error) {
		if eq(in.MemberID, cur.AssigneeMemberID) {
			return false, nil
		}
		if a.Role != "owner" {
			switch {
			case in.MemberID != nil && *in.MemberID != a.MemberID:
				return false, errAssign
			case in.MemberID != nil && cur.AssigneeMemberID != nil:
				return false, conflict(cur)
			case in.MemberID == nil && *cur.AssigneeMemberID != a.MemberID:
				return false, errAssign
			}
		}
		if in.MemberID != nil {
			if err := activeMember(ctx, tx, cur.TripID, *in.MemberID); err != nil {
				return false, err
			}
		}
		to = in.MemberID
		_, err := tx.Exec(ctx, `UPDATE prep.prep_items SET assignee_member_id = $2 WHERE id = $1`, cur.ID, in.MemberID)
		return true, err
	}, &out, "prep.item.assigned", func(m map[string]any) { m["assignee_member_id"] = to })
	return out, err
}

// Delete soft-deletes (the creator or the Owner). Deleting a deleted item succeeds (outbox replay).
func (s *Service) Delete(ctx context.Context, actor auth.Actor, in ItemRef) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		tripID, err := tripOf(ctx, tx, in.ItemID)
		if err != nil {
			return err
		}
		a, err := s.trips.AssertAccess(ctx, tx, actor, tripID, "prep.edit")
		if err != nil {
			return err
		}
		cur, err := item(ctx, tx, in.ItemID)
		if err != nil || cur.DeletedAt != nil {
			return err
		}
		if cur.CreatedByMemberID != a.MemberID && a.Role != "owner" {
			return errForbidden
		}
		var version int
		if err := tx.QueryRow(ctx, `UPDATE prep.prep_items SET deleted_at = now(), updated_at = now(), version = version + 1
			WHERE id = $1 RETURNING version`, cur.ID).Scan(&version); err != nil {
			return err
		}
		if err := publish(ctx, tx, tripID, "prep.item.deleted", a.MemberID, cur.ID, map[string]any{"title": cur.Title, "kind": cur.Kind}); err != nil {
			return err
		}
		return changelog.Append(ctx, tx, tripID, "prep_items", cur.ID, "delete", &version)
	})
}

// write is the shared shape of Update / done / Assign: lock the trip, load the live item, let apply change the
// row (false = nothing to do), then bump version + updated_at, append change_log, publish typ (unless empty)
// and return the new item.
func (s *Service) write(ctx context.Context, actor auth.Actor, id uuid.UUID,
	apply func(pgx.Tx, trip.Access, PrepItem) (bool, error), out *PrepItem, typ string, extra func(map[string]any)) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		tripID, err := tripOf(ctx, tx, id)
		if err != nil {
			return err
		}
		a, err := s.trips.AssertAccess(ctx, tx, actor, tripID, "prep.edit")
		if err != nil {
			return err
		}
		cur, err := item(ctx, tx, id)
		if err != nil {
			return err
		}
		if cur.DeletedAt != nil {
			return errItem
		}
		changed, err := apply(tx, a, cur)
		if err != nil {
			return err
		}
		if !changed {
			*out = cur
			return nil
		}
		var version int
		if err := tx.QueryRow(ctx, `UPDATE prep.prep_items SET updated_at = now(), version = version + 1 WHERE id = $1
			RETURNING version`, id).Scan(&version); err != nil {
			return err
		}
		var data map[string]any
		if typ != "" {
			data = map[string]any{"title": cur.Title, "kind": cur.Kind}
			if extra != nil {
				extra(data)
			}
		}
		if err := s.wrote(ctx, tx, tripID, id, version, typ, a.MemberID, data); err != nil {
			return err
		}
		*out, err = item(ctx, tx, id)
		return err
	})
}

// wrote appends the change_log row and, when typ is set, the domain event (History).
func (s *Service) wrote(ctx context.Context, tx pgx.Tx, tripID, id uuid.UUID, version int, typ string, actor uuid.UUID, data map[string]any) error {
	if err := changelog.Append(ctx, tx, tripID, "prep_items", id, "upsert", &version); err != nil {
		return err
	}
	if typ == "" {
		return nil
	}
	return publish(ctx, tx, tripID, typ, actor, id, data)
}

// MergeMember handles trip.member.merged {from, to} in the merge transaction: the placeholder's items (created,
// assigned, ticked) move to the real member.
func (s *Service) MergeMember(ctx context.Context, tx pgx.Tx, tripID, from, to, _ uuid.UUID) error {
	rows, _ := tx.Query(ctx, `UPDATE prep.prep_items SET
			assignee_member_id = CASE WHEN assignee_member_id = $2 THEN $3 ELSE assignee_member_id END,
			done_by_member_id = CASE WHEN done_by_member_id = $2 THEN $3 ELSE done_by_member_id END,
			created_by_member_id = CASE WHEN created_by_member_id = $2 THEN $3 ELSE created_by_member_id END,
			updated_at = now(), version = version + 1
		WHERE trip_id = $1 AND $2 IN (assignee_member_id, done_by_member_id, created_by_member_id)
		RETURNING id, version`, tripID, from, to)
	type moved struct {
		id      uuid.UUID
		version int
	}
	ms, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (moved, error) {
		var m moved
		return m, r.Scan(&m.id, &m.version)
	})
	if err != nil {
		return err
	}
	for _, m := range ms {
		if err := changelog.Append(ctx, tx, tripID, "prep_items", m.id, "upsert", &m.version); err != nil {
			return err
		}
	}
	return nil
}

// clientAt: the user's time of the action, never later than the server's (FR-HIS-07).
func clientAt(t *time.Time) time.Time {
	now := time.Now()
	if t == nil || t.After(now) {
		return now
	}
	return *t
}

func publish(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, typ string, actor, entity uuid.UUID, data map[string]any) error {
	return events.Publish(ctx, tx, events.Event{Type: typ, TripID: tripID, ActorMemberID: &actor, EntityID: entity, Data: data})
}
