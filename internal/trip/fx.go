package trip

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/changelog"
	"tripbunch/backend/internal/platform/db"
)

// GetFxRates: the trip's locked rates (FR-TRIP-10), every member.
func (s *Service) GetFxRates(ctx context.Context, actor auth.Actor, in TripRef) (TripFxRates, error) {
	var out TripFxRates
	err := s.read(ctx, func(tx pgx.Tx) error {
		if _, err := s.assertCan(ctx, tx, actor, in.TripID, "trip.view"); err != nil {
			return err
		}
		var err error
		out, err = fxRates(ctx, tx, in)
		return err
	})
	return out, err
}

func fxRates(ctx context.Context, tx pgx.Tx, in TripRef) (TripFxRates, error) {
	rows, _ := tx.Query(ctx, `SELECT currency, rate_to_base::text, updated_by_member_id, updated_at
		FROM trip.trip_fx_rates WHERE trip_id = $1 ORDER BY currency`, in.TripID)
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (TripFxRate, error) {
		var f TripFxRate
		err := r.Scan(&f.Currency, &f.RateToBase, &f.UpdatedByMemberID, &f.UpdatedAt)
		return f, err
	})
	if items == nil {
		items = []TripFxRate{}
	}
	return TripFxRates{Items: items}, err
}

// UpdateFxRates: Owner upserts rates by currency; currencies not sent stay (openapi note). Saved expenses
// keep their amount_base (FR-EXP-06). Archived / settled → 409 TRIP_LOCKED.
func (s *Service) UpdateFxRates(ctx context.Context, actor auth.Actor, in UpdateFxRatesInput) (TripFxRates, error) {
	f := fields{}
	if len(in.Items) == 0 {
		f["items"] = "at least one rate"
	}
	for _, it := range in.Items {
		f.currency("currency", it.Currency)
		if !rateRe.MatchString(it.RateToBase) || strings.Trim(it.RateToBase, "0.") == "" {
			f["rate_to_base"] = "must be > 0 with at most 10 integer and 8 decimal digits"
		}
	}
	if err := f.err(); err != nil {
		return TripFxRates{}, err
	}
	var out TripFxRates
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.assertCan(ctx, tx, actor, in.TripID, "trip.edit")
		if err != nil {
			return err
		}
		for _, it := range in.Items {
			if _, err := tx.Exec(ctx, `
				INSERT INTO trip.trip_fx_rates (trip_id, currency, rate_to_base, updated_by_member_id)
				VALUES ($1, $2, $3::numeric, $4)
				ON CONFLICT (trip_id, currency) DO UPDATE
				SET rate_to_base = EXCLUDED.rate_to_base, updated_by_member_id = EXCLUDED.updated_by_member_id, updated_at = now()`,
				in.TripID, it.Currency, it.RateToBase, a.MemberID); err != nil {
				return err
			}
		}
		// Whole table of the trip is one sync entity (schema.sql platform note).
		if err := changelog.Append(ctx, tx, in.TripID, "trip_fx_rates", in.TripID, "upsert", nil); err != nil {
			return err
		}
		out, err = fxRates(ctx, tx, TripRef{TripID: in.TripID})
		return err
	})
	return out, err
}

// GetFxReference: reference rates per USD (FR-TRIP-19). Empty until the daily FX job exists → 404.
func (s *Service) GetFxReference(ctx context.Context, actor auth.Actor) (FxReference, error) {
	out := FxReference{Rates: map[string]string{}}
	err := s.read(ctx, func(tx pgx.Tx) error {
		rows, _ := tx.Query(ctx, `SELECT currency, per_usd::text, as_of::text FROM trip.fx_reference_rates`)
		var cur, rate, asOf string
		_, err := pgx.ForEachRow(rows, []any{&cur, &rate, &asOf}, func() error {
			out.Rates[cur] = rate
			if asOf > out.AsOf {
				out.AsOf = asOf
			}
			return nil
		})
		return err
	})
	if err == nil && len(out.Rates) == 0 {
		err = apperr.New(apperr.NotFound, "no reference rates yet")
	}
	return out, err
}
