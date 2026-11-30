package sync

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	gosync "sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/google/uuid"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
)

// Hub is the realtime side of Sync (FR-SYNC-07, BACKEND §8): clients open WSS /v1/ws with the access token,
// send {"type":"subscribe","trip_id":…}, and get one RealtimeMessage per change_log row of that trip,
// built for them by the same loaders as delta pull. Commits NOTIFY trip_events "trip_id:seq" (platform/changelog.Append).
//
// ponytail: sockets in one map + mutex per process, sends in the LISTEN goroutine (a slow client delays
// others up to sendTimeout); a separate realtime service only past ~50k connections (BACKEND §8).
type Hub struct {
	svc  *Service
	mu   gosync.Mutex
	subs map[uuid.UUID]map[*client]bool // trip → subscribed clients
}

type client struct {
	conn   *websocket.Conn
	userID uuid.UUID
}

const (
	pingEvery   = 30 * time.Second
	sendTimeout = 5 * time.Second
)

func NewHub(svc *Service) *Hub { return &Hub{svc: svc, subs: map[uuid.UUID]map[*client]bool{}} }

// RealtimeMessage / RealtimeSubscribe: openapi schemas of the same name.
type (
	RealtimeMessage struct {
		Type    string    `json:"type"`
		TripID  uuid.UUID `json:"trip_id"`
		Seq     *int64    `json:"seq"`
		Entity  *string   `json:"entity"`
		Op      string    `json:"op"`
		ID      uuid.UUID `json:"id"`
		Version *int      `json:"version"`
		Data    any       `json:"data"`
	}
	RealtimeSubscribe struct {
		Type   string    `json:"type"`
		TripID uuid.UUID `json:"trip_id"`
	}
)

// channel types of BACKEND_CONTRACTS §9.6 by entity and op.
var types = map[string][2]string{ // entity → {upsert, delete}
	"trips":         {"trip.upserted", "trip.deleted"},
	"trip_members":  {"member.changed", "member.changed"},
	"trip_fx_rates": {"fx_rates.changed", "fx_rates.changed"},
	"trip_days":     {"trip_day.upserted", "trip_day.upserted"},
	"places":        {"place.upserted", "place.deleted"},
	"place_votes":   {"place_votes.changed", "place_votes.changed"},
	"expenses":      {"expense.upserted", "expense.deleted"},
	"settlements":   {"settlement.updated", "settlement.updated"},
}

// Run LISTENs on trip_events until ctx ends, reconnecting after errors. Clients that missed messages
// while it reconnected catch up by delta pull (they do on every reconnect, BACKEND §8).
func (h *Hub) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if err := h.listen(ctx); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "realtime listen stopped, retrying", "err", err)
			select {
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
			}
		}
	}
}

func (h *Hub) listen(ctx context.Context) error {
	conn, err := h.svc.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN trip_events"); err != nil {
		return err
	}
	for {
		n, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			conn.Conn().Close(context.Background()) // never hand a LISTENing connection back to the pool
			return err
		}
		trip, seqText, _ := strings.Cut(n.Payload, ":")
		tripID, err1 := uuid.Parse(trip)
		seq, err2 := strconv.ParseInt(seqText, 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		h.publish(ctx, tripID, seq)
	}
}

func (h *Hub) publish(ctx context.Context, tripID uuid.UUID, seq int64) {
	h.mu.Lock()
	var cs []*client
	for c := range h.subs[tripID] {
		cs = append(cs, c)
	}
	h.mu.Unlock()
	for _, c := range cs {
		it, ok, err := h.svc.change(ctx, tripID, seq, c.userID)
		if err != nil {
			// Left / removed / trip gone: stop sending (FR-SYNC-23). Anything else is logged.
			if _, expected := apperr.As(err); !expected {
				slog.WarnContext(ctx, "realtime build message", "err", err)
			}
			h.unsubscribe(c, tripID)
			continue
		}
		if !ok {
			continue
		}
		msg := RealtimeMessage{TripID: tripID, Seq: &it.Seq, Entity: &it.Entity, Op: it.Op, ID: it.ID, Version: it.Version, Data: it.Data}
		if t, known := types[it.Entity]; known {
			msg.Type = t[0]
			if it.Op == "delete" {
				msg.Type = t[1]
			}
		}
		sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
		if err := wsjson.Write(sendCtx, c.conn, msg); err != nil {
			c.conn.Close(websocket.StatusPolicyViolation, "too slow")
		}
		cancel()
	}
}

// ServeWS is GET /v1/ws behind httpx.Auth (Bearer at handshake).
func (h *Hub) ServeWS(w http.ResponseWriter, r *http.Request) {
	a, _ := auth.FromContext(r.Context())
	conn, err := websocket.Accept(w, r, nil) // mobile apps send no Origin; browsers from other sites are refused
	if err != nil {
		return
	}
	c := &client{conn: conn, userID: a.UserID}
	ctx, cancel := context.WithCancel(context.Background()) // r.Context is unusable after hijack
	defer cancel()
	defer h.drop(c)

	go func() {
		t := time.NewTicker(pingEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				pctx, pcancel := context.WithTimeout(ctx, pingEvery)
				err := conn.Ping(pctx)
				pcancel()
				if err != nil {
					conn.Close(websocket.StatusGoingAway, "ping timeout")
					cancel()
					return
				}
			}
		}
	}()

	for {
		var m RealtimeSubscribe
		if err := wsjson.Read(ctx, conn, &m); err != nil {
			return // closed by client, ping failure, or a non-JSON frame
		}
		switch m.Type {
		case "subscribe":
			if h.allowed(ctx, m.TripID, c.userID) {
				h.mu.Lock()
				if h.subs[m.TripID] == nil {
					h.subs[m.TripID] = map[*client]bool{}
				}
				h.subs[m.TripID][c] = true
				h.mu.Unlock()
			}
		case "unsubscribe":
			h.unsubscribe(c, m.TripID)
		}
	}
}

// allowed: active member of a live trip (FR-SYNC-23). Refused subscribes are silently ignored.
func (h *Hub) allowed(ctx context.Context, tripID, userID uuid.UUID) bool {
	var ok bool
	err := h.svc.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM trip.trip_members m JOIN trip.trips t ON t.id = m.trip_id
		WHERE m.trip_id = $1 AND m.user_id = $2 AND m.left_at IS NULL AND t.deleted_at IS NULL)`, tripID, userID).Scan(&ok)
	return err == nil && ok
}

func (h *Hub) unsubscribe(c *client, tripID uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.subs[tripID], c)
	if len(h.subs[tripID]) == 0 {
		delete(h.subs, tripID)
	}
}

func (h *Hub) drop(c *client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for tripID, cs := range h.subs {
		delete(cs, c)
		if len(cs) == 0 {
			delete(h.subs, tripID)
		}
	}
}
