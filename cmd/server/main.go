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

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"

	"tripbunch/backend/internal/api"
	"tripbunch/backend/internal/chat"
	"tripbunch/backend/internal/expense"
	"tripbunch/backend/internal/history"
	"tripbunch/backend/internal/itinerary"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/config"
	"tripbunch/backend/internal/platform/db"
	"tripbunch/backend/internal/platform/events"
	"tripbunch/backend/internal/prep"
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
	tokens := auth.NewTokens(cfg.JWTSigningKeys)
	trips := trip.NewService(pool)
	expenses := expense.NewService(pool, trips)
	settlements := settlement.NewService(pool, trips, expenses)
	trips.MemberRemoval = settlements
	trips.StatusChanged = settlements.StatusChanged // trip.trip.status_changed → Settlement, same transaction (FR-SET-10/11)
	chats := chat.NewService(pool, trips)
	preps := prep.NewService(pool, trips)
	trips.Archived = chats.DeleteAll                                                                     // trip.trip.archived → Chat, same transaction (BR-CHAT-04)
	trips.MemberMerged = func(ctx context.Context, tx pgx.Tx, tripID, from, to, actor uuid.UUID) error { // trip.member.merged (FR-MEM-05)
		if err := expenses.MergeMember(ctx, tx, tripID, from, to, actor); err != nil {
			return err
		}
		if err := settlements.MergeMember(ctx, tx, tripID, from, to, actor); err != nil {
			return err
		}
		if err := chats.MergeMember(ctx, tx, tripID, from, to, actor); err != nil { // BR-CHAT-02
			return err
		}
		return preps.MergeMember(ctx, tx, tripID, from, to, actor)
	}
	trips.BaseCurrency = expenses
	users := user.NewService(pool, tokens, cfg.GoogleClientIDs)
	trips.Users = users
	trips.PublicBaseURL = cfg.PublicBaseURL
	users.RemoveTrips = trips.RemoveUser // user.user.deleted → Trip, same transaction (FR-USER-09/15)

	itineraries := itinerary.NewService(pool, trips)
	trips.DatesChanged = itineraries.DatesChanged // trip.trip.created / dates_changed → Itinerary, same transaction (FR-MAP-01)

	expenses.TripDays = func(ctx context.Context, tx pgx.Tx, tripID uuid.UUID) ([]string, error) { // GET /me/stats day counts
		ds, err := itineraries.SyncDays(ctx, tx, tripID, nil)
		dates := make([]string, len(ds))
		for i, d := range ds {
			dates[i] = d.Date
		}
		return dates, err
	}

	syncs := sync.NewService(pool, trips, itineraries, expenses, settlements, chats, preps)
	services := api.Services{
		User:       users,
		Trip:       trips,
		Itinerary:  itineraries,
		Expense:    expenses,
		Settlement: settlements,
		Sync:       syncs,
		Realtime:   sync.NewHub(syncs),
		History:    history.NewService(pool, trips),
		Chat:       chats,
		Prep:       preps,
	}

	queue, err := startRiver(ctx, pool, services.History, users, cfg.Mode.RunsWorker())
	if err != nil {
		return err
	}
	events.Outbox = queue
	defer func() { // finish running jobs (BACKEND §15.2); a no-op for the insert-only client
		stopCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := queue.Stop(stopCtx); err != nil {
			slog.Error("river stop", "err", err)
		}
	}()
	if !cfg.Mode.RunsAPI() {
		<-ctx.Done()
		return nil
	}

	go services.Realtime.Run(ctx) // LISTEN trip_events → /v1/ws subscribers (BACKEND §8)
	handler, err := api.NewHandler(services, cfg, pool, tokens)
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

// startRiver migrates River's tables (river_job…, idempotent, every start) and returns the outbox client
// (ADR-003, BACKEND §5). work = this process runs the workers and the periodic guest cleanup (APP_MODE worker /
// all); otherwise it only inserts.
func startRiver(ctx context.Context, pool *pgxpool.Pool, hist *history.Service, users *user.Service, work bool) (*river.Client[pgx.Tx], error) {
	driver := riverpgxv5.New(pool)
	migrator, err := rivermigrate.New(driver, nil)
	if err != nil {
		return nil, err
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		return nil, fmt.Errorf("river migrate: %w", err)
	}
	workers := river.NewWorkers()
	river.AddWorker(workers, &history.Worker{S: hist})
	river.AddWorker(workers, &user.CleanupWorker{S: users})
	rc := &river.Config{Workers: workers, Logger: slog.Default()}
	if work {
		rc.Queues = map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: 10}}
		// Guest cleanup once a day (FR-USER-15); River runs periodic jobs on the elected leader only.
		rc.PeriodicJobs = []*river.PeriodicJob{river.NewPeriodicJob(river.PeriodicInterval(24*time.Hour),
			func() (river.JobArgs, *river.InsertOpts) { return user.CleanupArgs{}, nil }, &river.PeriodicJobOpts{RunOnStart: true})}
	}
	client, err := river.NewClient(driver, rc)
	if err != nil {
		return nil, err
	}
	if work {
		if err := client.Start(ctx); err != nil {
			return nil, err
		}
	}
	return client, nil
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
