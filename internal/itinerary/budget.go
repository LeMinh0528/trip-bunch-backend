package itinerary

import (
	"context"
	"math/big"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/db"
	"tripbunch/backend/internal/platform/money"
)

// GetBudget is the estimated budget in base currency (FR-MAP-21): every cost of places in a day plus budget
// items (also day-less ones, trip total only); Wishlist places never count. per_person × active members.
// Converted with the trip's locked rate, else the reference rate (uses_reference_rate); a cost with neither
// is left out and its place listed in missing_rate_place_ids.
func (s *Service) GetBudget(ctx context.Context, actor auth.Actor, in TripRef) (TripBudget, error) {
	var out TripBudget
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.trips.AssertAccess(ctx, tx, actor, in.TripID, "trip.view")
		if err != nil {
			return err
		}
		out, err = s.budget(ctx, tx, in.TripID, a.BaseCurrency)
		return err
	})
	return out, err
}

// budget computes GetBudget in the caller's transaction; export it when Expense stats need
// getEstimatedBudget (BACKEND_CONTRACTS §3.6).
func (s *Service) budget(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, base string) (TripBudget, error) {
	out := TripBudget{Currency: base, Days: []BudgetDay{}, MissingRatePlaceIDs: []uuid.UUID{}}
	fx, err := s.trips.SyncFxRates(ctx, tx, tripID)
	if err != nil {
		return out, err
	}
	locked := map[string]*big.Rat{}
	for _, r := range fx.Items {
		if q, ok := money.ParseRate(r.RateToBase); ok {
			locked[r.Currency] = q
		}
	}
	ref, err := s.trips.ReferenceRates(ctx, tx)
	if err != nil {
		return out, err
	}
	members, err := s.trips.ActiveMemberCount(ctx, tx, tripID)
	if err != nil {
		return out, err
	}
	ds, err := days(ctx, tx, `trip_id = $1`, tripID)
	if err != nil {
		return out, err
	}
	byDay := map[uuid.UUID]*BudgetDay{}
	for _, d := range ds {
		out.Days = append(out.Days, BudgetDay{DayID: d.ID, Date: d.Date})
	}
	for i := range out.Days {
		byDay[out.Days[i].DayID] = &out.Days[i]
	}

	rows, _ := tx.Query(ctx, `
		SELECT p.id, p.day_id, c.amount, c.currency, c.type
		FROM itinerary.places p JOIN itinerary.place_estimated_costs c ON c.place_id = p.id
		WHERE p.trip_id = $1 AND p.deleted_at IS NULL AND (p.day_id IS NOT NULL OR p.kind = 'budget_item')
		ORDER BY p.id, c.position`, tripID)
	missing := map[uuid.UUID]bool{}
	var placeID uuid.UUID
	var dayID *uuid.UUID
	var c EstimatedCost
	_, err = pgx.ForEachRow(rows, []any{&placeID, &dayID, &c.Amount, &c.Currency, &c.Type}, func() error {
		amount := c.Amount
		if c.Type == "per_person" {
			amount *= int64(members)
		}
		v, usesRef, ok := convert(money.Money{Amount: amount, Currency: c.Currency}, base, locked, ref)
		if !ok {
			if !missing[placeID] {
				missing[placeID] = true
				out.MissingRatePlaceIDs = append(out.MissingRatePlaceIDs, placeID)
			}
			return nil
		}
		out.Total += v
		out.UsesReferenceRate = out.UsesReferenceRate || usesRef
		if dayID != nil {
			if d := byDay[*dayID]; d != nil {
				d.Amount += v
				d.UsesReferenceRate = d.UsesReferenceRate || usesRef
			}
		}
		return nil
	})
	return out, err
}

// convert m to base: same currency as is, else the trip's rate (1 m.Currency = rate base), else the reference
// cross rate per_usd(base) / per_usd(m.Currency) (FR-TRIP-19). ok = false when neither exists.
func convert(m money.Money, base string, locked map[string]*big.Rat, ref map[string]string) (int64, bool, bool) {
	if m.Currency == base {
		return m.Amount, false, true
	}
	rate, usesRef := locked[m.Currency], false
	if rate == nil {
		b, okB := money.ParseDecimal(ref[base])
		c, okC := money.ParseDecimal(ref[m.Currency])
		if !okB || !okC || c.Sign() == 0 {
			return 0, false, false
		}
		rate, usesRef = new(big.Rat).Quo(b, c), true
	}
	v, err := money.Convert(m, base, rate)
	if err != nil {
		return 0, false, false
	}
	return v.Amount, usesRef, true
}
