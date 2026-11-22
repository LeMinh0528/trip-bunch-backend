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
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/expense"
	"tripbunch/backend/internal/history"
	"tripbunch/backend/internal/itinerary"
	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/config"
	"tripbunch/backend/internal/platform/httpx"
	"tripbunch/backend/internal/settlement"
	"tripbunch/backend/internal/sync"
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
	Sync       *sync.Service
	History    *history.Service
}

// NewHandler returns the whole HTTP surface wrapped in the BACKEND §3 middleware chain.
// Auth is applied per route (routes.go) because a few /v1 operations are public.
func NewHandler(s Services, cfg *config.Config, pool *pgxpool.Pool) (http.Handler, error) {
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
	registerV1(mux, s)

	return httpx.Chain(mux,
		httpx.Recover,
		httpx.RequestID,
		httpx.Log,
		httpx.AppVersion(cfg.MinAppVersionAndroid, cfg.MinAppVersionIOS),
	), nil
}

// actor is the verified caller, or the zero Actor until httpx.Auth verifies tokens.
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

// reply writes err as the error envelope, or v with status (v == nil → empty body).
func reply(w http.ResponseWriter, r *http.Request, status int, v any, err error) {
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, status, v)
}
