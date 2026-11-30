// Package httpx holds the HTTP middleware chain of BACKEND §3:
// recover → request-id → slog → app version (426) → auth → handler, plus the error writer.
// Each middleware is a plain func(http.Handler) http.Handler.
package httpx

import (
	"context"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/google/uuid"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/config"
)

// Chain applies mws so that the first one is the outermost.
func Chain(h http.Handler, mws ...func(http.Handler) http.Handler) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}

// Recover turns a panic into a logged 500 so one bad request never kills the process.
func Recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler { // client went away; let net/http handle it
					panic(v)
				}
				slog.ErrorContext(r.Context(), "panic", "panic", v, "stack", string(debug.Stack()))
				WriteError(w, r, apperr.New(apperr.Internal, "internal error"))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type requestIDKey struct{}

// RequestID gives every request an id, echoed in X-Request-ID and attached to log lines (NFR-09).
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := uuid.NewString()
		w.Header().Set("X-Request-ID", id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id)))
	})
}

func RequestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach Flush/Hijack (needed by /v1/ws later).
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// Log writes one JSON line per request with duration_ms (NFR-01 is measured from these lines, BACKEND §10).
// ponytail: no user_id / trip_id yet; add them once auth sets the actor (NFR-09).
func Log(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		if rec.status == 0 { // handler wrote nothing: net/http sends 200
			rec.status = http.StatusOK
		}
		slog.InfoContext(r.Context(), "http",
			"request_id", RequestIDFrom(r.Context()),
			"method", r.Method,
			"path", r.URL.Path, // path only: query strings may carry tokens
			"status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}

// AppVersion rejects /v1 calls from app builds older than MIN_APP_VERSION_<PLATFORM> with 426
// UPGRADE_REQUIRED, before auth so /v1/auth/refresh is blocked too. Missing or unreadable
// headers pass (FR-USER-17, BACKEND §13.3).
func AppVersion(minAndroid, minIOS *config.Version) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/v1/") {
				var least *config.Version
				switch strings.ToLower(r.Header.Get("X-App-Platform")) {
				case "android":
					least = minAndroid
				case "ios":
					least = minIOS
				}
				if least != nil {
					if v, ok := config.ParseVersion(r.Header.Get("X-App-Version")); ok && v.Less(*least) {
						WriteError(w, r, apperr.New(apperr.UpgradeRequired, "please update the app"))
						return
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// Auth guards one route: the bearer token must be a valid access token (auth.Tokens.Verify);
// the caller is then put in the context as auth.Actor. Anything else → 401.
//
// ponytail: stateless check, no DB hit, so a logged-out session's access token works until it
// expires (≤ 1h). Look up user.sessions here if instant revocation is ever needed.
func Auth(verify func(token string) (auth.Actor, error)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok || strings.TrimSpace(token) == "" {
				WriteError(w, r, apperr.New(apperr.Unauthenticated, "missing bearer token"))
				return
			}
			a, err := verify(token)
			if err != nil {
				WriteError(w, r, apperr.New(apperr.Unauthenticated, "invalid or expired access token"))
				return
			}
			next.ServeHTTP(w, r.WithContext(auth.WithActor(r.Context(), a)))
		})
	}
}
