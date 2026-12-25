// Package api is the HTTP adapter: it maps every /v1 operation of api/openapi.yaml to a domain
// service call, composes cross-domain reads (BACKEND §2.2), and serves the non-API web
// endpoints (BACKEND §14) and health checks.
//
// The /v1 part (routes.go) is a hand-written stand-in. It will be replaced by oapi-codegen v2
// strict-server + std-http-server output generated from api/openapi.yaml (ADR-004), with
// kin-openapi request validation; keep only thin adapters here when that lands.
package api

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/chat"
	"tripbunch/backend/internal/expense"
	"tripbunch/backend/internal/history"
	"tripbunch/backend/internal/itinerary"
	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/config"
	"tripbunch/backend/internal/platform/httpx"
	"tripbunch/backend/internal/prep"
	"tripbunch/backend/internal/settlement"
	syncdomain "tripbunch/backend/internal/sync"
	"tripbunch/backend/internal/trip"
	"tripbunch/backend/internal/user"
)

// Services are the concrete domain services, built by cmd/server.
type Services struct {
	User       *user.Service
	Trip       *trip.Service
	Itinerary  *itinerary.Service
	Expense    *expense.Service
	Settlement *settlement.Service
	Sync       *syncdomain.Service
	Realtime   *syncdomain.Hub
	History    *history.Service
	Chat       *chat.Service
	Prep       *prep.Service
}

// NewHandler returns the whole HTTP surface wrapped in the BACKEND §3 middleware chain.
// Auth is applied per route (routes.go) because a few /v1 operations are public.
func NewHandler(s Services, cfg *config.Config, pool *pgxpool.Pool, tokens *auth.Tokens) (http.Handler, error) {
	mux := http.NewServeMux()

	// Process alive (UptimeRobot, ADR-015).
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok\n"))
	})
	// Ready = DB reachable (BACKEND §10, used after a restore in §15.3).
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := pool.Ping(ctx); err != nil {
			http.Error(w, "db not ready", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok\n"))
	})

	if err := registerWeb(mux, cfg); err != nil {
		return nil, err
	}
	registerV1(mux, s, tokens)

	return httpx.Chain(mux,
		httpx.Recover,
		httpx.RequestID,
		httpx.Log,
		httpx.AppVersion(cfg.MinAppVersionAndroid, cfg.MinAppVersionIOS),
	), nil
}

// actor is the caller verified by httpx.Auth; zero Actor on public routes.
func actor(r *http.Request) auth.Actor {
	a, _ := auth.FromContext(r.Context())
	return a
}

// pathID parses a UUID path value; on failure it writes 422 and returns false.
func pathID(w http.ResponseWriter, r *http.Request, name string) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue(name))
	if err != nil {
		httpx.WriteError(w, r, apperr.Validation(map[string]string{name: "must be a UUID"}))
		return uuid.Nil, false
	}
	return id, true
}

// joinToken validates the join link token: 22 chars of base64url (FR-MEM-01).
func joinToken(s string) bool {
	if len(s) != 22 {
		return false
	}
	for _, c := range s {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// decode reads a JSON body of at most 1 MiB into v; on failure it writes 422 and returns false.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(v); err != nil {
		httpx.WriteError(w, r, apperr.Validation(map[string]string{"body": "invalid JSON"}))
		return false
	}
	return true
}

// createdStatus: 201 for a new resource, 200 for an idempotent replay of the same id (FR-SYNC-20).
func createdStatus(created bool) int {
	if created {
		return http.StatusCreated
	}
	return http.StatusOK
}

// clientAt reads X-Client-At (RFC 3339, FR-SYNC-02); missing or unreadable → nil (server time is used).
func clientAt(r *http.Request) *time.Time {
	t, err := time.Parse(time.RFC3339, r.Header.Get("X-Client-At"))
	if err != nil {
		return nil
	}
	return &t
}

// queryBool reads an optional true/false query parameter; on failure it writes 422 and returns false.
func queryBool(w http.ResponseWriter, r *http.Request, name string) (bool, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return false, true
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		httpx.WriteError(w, r, apperr.Validation(map[string]string{name: "must be true or false"}))
		return false, false
	}
	return b, true
}

// queryInt reads an optional integer query parameter (0 when absent); on failure it writes 422.
func queryInt(w http.ResponseWriter, r *http.Request, name string) (int, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return 0, true
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		httpx.WriteError(w, r, apperr.Validation(map[string]string{name: "must be an integer"}))
		return 0, false
	}
	return n, true
}

// reply writes err as the error envelope, or v with status (v == nil → empty body).
func reply(w http.ResponseWriter, r *http.Request, status int, v any, err error) {
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, status, v)
}

// windowLimit allows max hits per key in each fixed window.
// ponytail: in RAM, per process, whole map reset every window; enough for one instance
// (BACKEND §7 rate limit). Move to Postgres if more instances or abuse show up.
type windowLimit struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	start  time.Time
	hits   map[string]int
}

func newWindowLimit(max int, window time.Duration) *windowLimit {
	return &windowLimit{max: max, window: window, start: time.Now(), hits: map[string]int{}}
}

func (l *windowLimit) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Since(l.start) > l.window {
		l.start, l.hits = time.Now(), map[string]int{}
	}
	l.hits[key]++
	return l.hits[key] <= l.max
}

// clientIP trusts CF-Connecting-IP: the server port is bound to 127.0.0.1 (compose.yaml), so
// outside traffic only arrives through cloudflared, which sets that header.
func clientIP(r *http.Request) string {
	if ip := r.Header.Get("CF-Connecting-IP"); ip != "" {
		return ip
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}
