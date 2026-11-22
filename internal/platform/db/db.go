// Package db opens the Postgres pool and runs transactions (BACKEND §3).
package db

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Open connects and pings so a bad DATABASE_URL fails at startup, not on the first request.
func Open(ctx context.Context, url string) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("db open: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("db ping: %w", err)
	}
	return pool, nil
}

// WithTx runs fn in one READ COMMITTED transaction: commit if fn returns nil, rollback otherwise.
// Every write follows BACKEND §3: trip.AssertCan → domain tables → changelog.Append → events.Publish.
func WithTx(ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, pool, fn)
}
