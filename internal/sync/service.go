// Package sync is the Sync infrastructure (Domain Requirements §9): delta pull /changes and the /ws
// realtime hub (hub.go). It reads every domain's data through their read-only views but never writes
// a domain table (BACKEND §2.2).
package sync

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/chat"
	"tripbunch/backend/internal/expense"
	"tripbunch/backend/internal/itinerary"
	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/db"
	"tripbunch/backend/internal/prep"
	"tripbunch/backend/internal/settlement"
	"tripbunch/backend/internal/trip"
)

// MaxLimit is the page size cap of delta pull (FR-SYNC-24).
const MaxLimit = 500

type Service struct {
	pool      *pgxpool.Pool
	trips     *trip.Service
	itinerary *itinerary.Service
	expenses  *expense.Service
	settles   *settlement.Service
	chat      *chat.Service
	prep      *prep.Service
	loaders   map[string]loader
	order     []string // snapshot order: parents before children
}

// loader returns the latest row of each id of one entity for the viewer; ids nil = every current row of
// the trip (snapshot). A missing id means the row is gone and is sent as a delete.
type loader func(ctx context.Context, tx pgx.Tx, v viewer, ids []uuid.UUID) (map[uuid.UUID]entry, error)

type entry struct {
	data    any
	version *int
}

// viewer is the caller resolved for one trip: an active member (FR-SYNC-23).
type viewer struct {
	tripID, userID, memberID uuid.UUID
}

func NewService(pool *pgxpool.Pool, trips *trip.Service, itin *itinerary.Service, exp *expense.Service, st *settlement.Service, ch *chat.Service, pr *prep.Service) *Service {
	s := &Service{pool: pool, trips: trips, itinerary: itin, expenses: exp, settles: st, chat: ch, prep: pr}
	// One entry per ChangeEntity (BACKEND §4.2).
	s.loaders = map[string]loader{
		"trips": func(ctx context.Context, tx pgx.Tx, v viewer, _ []uuid.UUID) (map[uuid.UUID]entry, error) {
			t, err := s.trips.SyncTrip(ctx, tx, v.tripID, v.memberID)
			if err != nil {
				return nil, err
			}
			return map[uuid.UUID]entry{t.ID: {t, &t.Version}}, nil
		},
		"trip_members": func(ctx context.Context, tx pgx.Tx, v viewer, ids []uuid.UUID) (map[uuid.UUID]entry, error) {
			ms, err := s.trips.SyncMembers(ctx, tx, v.tripID, ids)
			out := make(map[uuid.UUID]entry, len(ms))
			for _, m := range ms {
				out[m.ID] = entry{m, &m.Version}
			}
			return out, err
		},
		"trip_fx_rates": func(ctx context.Context, tx pgx.Tx, v viewer, _ []uuid.UUID) (map[uuid.UUID]entry, error) {
			f, err := s.trips.SyncFxRates(ctx, tx, v.tripID)
			return map[uuid.UUID]entry{v.tripID: {data: f}}, err
		},
		"trip_days": func(ctx context.Context, tx pgx.Tx, v viewer, ids []uuid.UUID) (map[uuid.UUID]entry, error) {
			ds, err := s.itinerary.SyncDays(ctx, tx, v.tripID, ids)
			out := make(map[uuid.UUID]entry, len(ds))
			for _, d := range ds {
				out[d.ID] = entry{d, &d.Version}
			}
			return out, err
		},
		"places": func(ctx context.Context, tx pgx.Tx, v viewer, ids []uuid.UUID) (map[uuid.UUID]entry, error) {
			ps, err := s.itinerary.SyncPlaces(ctx, tx, v.tripID, ids)
			out := make(map[uuid.UUID]entry, len(ps))
			for _, p := range ps {
				out[p.ID] = entry{p, &p.Version}
			}
			return out, err
		},
		"expenses": func(ctx context.Context, tx pgx.Tx, v viewer, ids []uuid.UUID) (map[uuid.UUID]entry, error) {
			es, err := s.expenses.SyncExpenses(ctx, tx, v.tripID, ids)
			out := make(map[uuid.UUID]entry, len(es))
			for _, e := range es {
				out[e.ID] = entry{e, &e.Version}
			}
			return out, err
		},
		"settlements": func(ctx context.Context, tx pgx.Tx, v viewer, ids []uuid.UUID) (map[uuid.UUID]entry, error) {
			ss, err := s.settles.SyncSettlements(ctx, tx, v.tripID, ids)
			out := make(map[uuid.UUID]entry, len(ss))
			for _, x := range ss {
				out[x.ID] = entry{x, &x.Version}
			}
			return out, err
		},
		"place_votes": func(ctx context.Context, tx pgx.Tx, v viewer, ids []uuid.UUID) (map[uuid.UUID]entry, error) {
			vs, err := s.itinerary.SyncVotes(ctx, tx, v.tripID, ids)
			out := make(map[uuid.UUID]entry, len(vs))
			for _, pv := range vs {
				out[pv.PlaceID] = entry{data: pv}
			}
			return out, err
		},
		"prep_items": func(ctx context.Context, tx pgx.Tx, v viewer, ids []uuid.UUID) (map[uuid.UUID]entry, error) {
			ps, err := s.prep.SyncItems(ctx, tx, v.tripID, ids)
			out := make(map[uuid.UUID]entry, len(ps))
			for _, p := range ps {
				out[p.ID] = entry{p, &p.Version}
			}
			return out, err
		},
		// Delta pull / realtime only, never called with ids nil: not in s.order (chat loads via GET /messages).
		"chat_messages": func(ctx context.Context, tx pgx.Tx, v viewer, ids []uuid.UUID) (map[uuid.UUID]entry, error) {
			ms, err := s.chat.SyncMessages(ctx, tx, v.tripID, ids)
			out := make(map[uuid.UUID]entry, len(ms))
			for _, m := range ms {
				out[m.ID] = entry{m, &m.Version}
			}
			return out, err
		},
	}
	s.order = []string{"trips", "trip_members", "trip_fx_rates", "trip_days", "places", "place_votes", "expenses", "settlements", "prep_items"}
	return s
}

// ChangePage / ChangeItem: openapi schemas of the same name.
type (
	ChangePage struct {
		Items      []ChangeItem `json:"items"`
		NextCursor int64        `json:"next_cursor"`
		HasMore    bool         `json:"has_more"`
	}
	ChangeItem struct {
		Seq     int64     `json:"seq"`
		Entity  string    `json:"entity"`
		Op      string    `json:"op"`
		ID      uuid.UUID `json:"id"`
		Version *int      `json:"version"`
		Data    any       `json:"data"`
	}
)

// GetChangesInput: TripID + ?since (nil = whole trip) &limit (0 = MaxLimit).
type GetChangesInput struct {
	TripID uuid.UUID
	Since  *int64
	Limit  int
}

var (
	errNotFound  = apperr.New(apperr.NotFound, "trip not found")
	errForbidden = apperr.New(apperr.ForbiddenRole, "not an active member of this trip")
	errExpired   = apperr.New(apperr.CursorExpired, "cursor expired, download the whole trip again")
)

// GetChanges is delta pull (FR-SYNC-06, FR-SYNC-24): with since, the latest version of every entity changed
// after since, in seq order, at most limit change_log rows per page; without since, every current entity of
// the trip with next_cursor = the trip's current seq (no paging, openapi ponytail).
func (s *Service) GetChanges(ctx context.Context, actor auth.Actor, in GetChangesInput) (ChangePage, error) {
	if in.Limit == 0 {
		in.Limit = MaxLimit
	}
	if in.Limit < 1 || in.Limit > MaxLimit {
		return ChangePage{}, apperr.Validation(map[string]string{"limit": "must be 1-500"})
	}
	if in.Since != nil && *in.Since < 0 {
		return ChangePage{}, apperr.Validation(map[string]string{"since": "must be >= 0"})
	}
	var out ChangePage
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		// The cursor is read before any entity: an entity read later can only be newer, and the next delta
		// pull re-sends it (clients skip versions they already have).
		st, err := s.tripState(ctx, tx, in.TripID, actor.UserID)
		if err != nil {
			return err
		}
		if in.Since == nil {
			if st.deleted {
				return errNotFound
			}
			out, err = s.snapshot(ctx, tx, st)
			return err
		}
		if st.expired(*in.Since) {
			return errExpired
		}
		out, err = s.delta(ctx, tx, st.viewer, *in.Since, in.Limit)
		return err
	})
	return out, err
}

type tripState struct {
	viewer
	seq     int64  // trips.change_seq
	minSeq  *int64 // oldest change_log row kept (nil = none)
	deleted bool
}

// expired: cursor past the trip's seq (server restored from a backup, BACKEND §15.3), or rows after it
// were cleaned (> 30 days, BACKEND §4.2).
func (st tripState) expired(since int64) bool {
	if since > st.seq {
		return true
	}
	return since < st.seq && (st.minSeq == nil || *st.minSeq > since+1)
}

// tripState resolves the caller as an active member. A deleted trip stays readable by its members so an
// offline client learns the deletion (tombstone); people who left or only asked to join get 403 (FR-SYNC-23).
func (s *Service) tripState(ctx context.Context, tx pgx.Tx, tripID, userID uuid.UUID) (tripState, error) {
	st := tripState{viewer: viewer{tripID: tripID, userID: userID}}
	var member *uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT t.change_seq, t.deleted_at IS NOT NULL, m.id,
		       (SELECT min(seq) FROM platform.change_log WHERE trip_id = t.id)
		FROM trip.trips t
		LEFT JOIN trip.trip_members m ON m.trip_id = t.id AND m.user_id = $2 AND m.left_at IS NULL
		WHERE t.id = $1`, tripID, userID).Scan(&st.seq, &st.deleted, &member, &st.minSeq)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, errNotFound
	}
	if err != nil {
		return st, err
	}
	if member == nil {
		return st, errForbidden
	}
	st.memberID = *member
	return st, nil
}

func (s *Service) snapshot(ctx context.Context, tx pgx.Tx, st tripState) (ChangePage, error) {
	page := ChangePage{Items: []ChangeItem{}, NextCursor: st.seq}
	for _, entity := range s.order {
		rows, err := s.loaders[entity](ctx, tx, st.viewer, nil)
		if err != nil {
			return page, err
		}
		for id, e := range rows {
			page.Items = append(page.Items, ChangeItem{Seq: st.seq, Entity: entity, Op: "upsert", ID: id, Version: e.version, Data: e.data})
		}
	}
	return page, nil
}

type change struct {
	seq     int64
	entity  string
	id      uuid.UUID
	op      string
	version *int
}

func (s *Service) delta(ctx context.Context, tx pgx.Tx, v viewer, since int64, limit int) (ChangePage, error) {
	rows, _ := tx.Query(ctx, `
		SELECT seq, entity, entity_id, op, version FROM platform.change_log
		WHERE trip_id = $1 AND seq > $2 ORDER BY seq LIMIT $3`, v.tripID, since, limit+1)
	cs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (change, error) {
		var c change
		return c, r.Scan(&c.seq, &c.entity, &c.id, &c.op, &c.version)
	})
	if err != nil {
		return ChangePage{}, err
	}
	page := ChangePage{Items: []ChangeItem{}, NextCursor: since}
	if len(cs) > limit {
		cs, page.HasMore = cs[:limit], true
	}
	if len(cs) > 0 {
		page.NextCursor = cs[len(cs)-1].seq
	}
	page.Items, err = s.items(ctx, tx, v, cs)
	return page, err
}

// items turns change rows into ChangeItems: one per entity id (its latest row), data loaded per entity.
func (s *Service) items(ctx context.Context, tx pgx.Tx, v viewer, cs []change) ([]ChangeItem, error) {
	type key struct {
		entity string
		id     uuid.UUID
	}
	latest := map[key]change{}
	for _, c := range cs {
		latest[key{c.entity, c.id}] = c
	}
	upserts := map[string][]uuid.UUID{}
	for k, c := range latest {
		if c.op == "upsert" {
			upserts[k.entity] = append(upserts[k.entity], k.id)
		}
	}
	loaded := map[string]map[uuid.UUID]entry{}
	for entity, ids := range upserts {
		load, ok := s.loaders[entity]
		if !ok {
			return nil, errors.New("sync: no loader for entity " + entity)
		}
		rows, err := load(ctx, tx, v, ids)
		if err != nil {
			return nil, err
		}
		loaded[entity] = rows
	}
	items := make([]ChangeItem, 0, len(latest))
	for k, c := range latest {
		it := ChangeItem{Seq: c.seq, Entity: k.entity, Op: c.op, ID: k.id, Version: c.version}
		if c.op == "upsert" {
			if e, ok := loaded[k.entity][k.id]; ok {
				it.Data = e.data
			} else {
				it.Op = "delete" // row gone since (hard delete): nothing to show
			}
		}
		items = append(items, it)
	}
	slices.SortFunc(items, func(a, b ChangeItem) int { return cmp.Compare(a.Seq, b.Seq) })
	return items, nil
}

// change loads one change_log row as the viewer sees it (realtime); ok = false when it no longer exists.
func (s *Service) change(ctx context.Context, tripID uuid.UUID, seq int64, userID uuid.UUID) (it ChangeItem, ok bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		st, err := s.tripState(ctx, tx, tripID, userID)
		if err != nil {
			return err
		}
		var c change
		err = tx.QueryRow(ctx, `SELECT seq, entity, entity_id, op, version FROM platform.change_log
			WHERE trip_id = $1 AND seq = $2`, tripID, seq).Scan(&c.seq, &c.entity, &c.id, &c.op, &c.version)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		items, err := s.items(ctx, tx, st.viewer, []change{c})
		if err != nil {
			return err
		}
		it, ok = items[0], true
		return nil
	})
	return it, ok, err
}
