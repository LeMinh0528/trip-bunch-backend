// Command server runs the TripBunch backend: API, River worker, or both (APP_MODE, BACKEND §15.1).
// Dependencies are built by hand here, including the trip ports (BACKEND §2.2).
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"tripbunch/backend/internal/api"
	"tripbunch/backend/internal/expense"
	"tripbunch/backend/internal/history"
	"tripbunch/backend/internal/itinerary"
	"tripbunch/backend/internal/platform/config"
	"tripbunch/backend/internal/platform/db"
	"tripbunch/backend/internal/settlement"
	"tripbunch/backend/internal/sync"
	"tripbunch/backend/internal/trip"
	"tripbunch/backend/internal/user"
)

func main() {
	if err := run(); err != nil {
		slog.Error("server stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	slog.SetDefault(newLogger(cfg.LogLevel))

	// First SIGTERM/SIGINT starts a graceful shutdown; a second one kills the process.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	// Lower domains import upper ones (expense → trip, settlement → expense); trip gets its
	// ports filled afterwards so it never imports them.
	trips := trip.NewService(pool)
	expenses := expense.NewService(pool, trips)
	settlements := settlement.NewService(pool, trips, expenses)
	trips.MemberRemoval = settlements
	trips.BaseCurrency = expenses

	services := api.Services{
		User:       user.NewService(pool),
		Trip:       trips,
		Itinerary:  itinerary.NewService(pool, trips),
		Expense:    expenses,
		Settlement: settlements,
		Sync:       sync.NewService(pool, trips),
		History:    history.NewService(pool, trips),
	}

	if cfg.Mode.RunsWorker() {
		// TODO(worker): River client (riverqueue/river + riverpgxv5) with the outbox dispatch,
		// history, report and periodic jobs (BACKEND §5); call riverClient.Stop on shutdown.
		slog.Warn("worker requested but not implemented yet", "mode", cfg.Mode)
	}
	if !cfg.Mode.RunsAPI() {
		<-ctx.Done()
		return nil
	}

	handler, err := api.NewHandler(services, cfg, pool)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout: /v1/ws connections are long-lived.
	}

	errc := make(chan error, 1)
	go func() {
		slog.Info("http listening", "addr", cfg.HTTPAddr, "mode", cfg.Mode)
		errc <- srv.ListenAndServe()
	}()

	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("http: %w", err)
		}
		return nil
	case <-ctx.Done():
	}

	slog.Info("shutting down")
	// Let in-flight requests finish (BACKEND §10, §15.2); compose stop_grace_period is longer.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("http shutdown: %w", err)
	}
	return nil
}

// newLogger writes JSON lines and masks sensitive fields (BACKEND §7 Log).
func newLogger(level slog.Level) *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			switch strings.ToLower(a.Key) {
			case "email", "token", "id_token", "access_token", "refresh_token", "reauth_token", "authorization":
				return slog.String(a.Key, "[redacted]")
			}
			return a
		},
	}))
}
