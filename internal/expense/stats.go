package expense

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/db"
	"tripbunch/backend/internal/trip"
)

// Response types (openapi schemas).
type (
	ExpenseSummary struct {
		Currency     string          `json:"currency"`
		TotalSpent   int64           `json:"total_spent"`
		TotalFund    int64           `json:"total_fund"`
		AvgPerPerson int64           `json:"avg_per_person"`
		Members      []MemberSummary `json:"members"`
	}
	MemberSummary struct {
		MemberID uuid.UUID `json:"member_id"`
		Paid     int64     `json:"paid"`
		Share    int64     `json:"share"`
	}
	ExpenseStats struct {
		Currency        string           `json:"currency"`
		TotalSpent      int64            `json:"total_spent"`
		EstimatedBudget int64            `json:"estimated_budget"` // filled by internal/api from Itinerary (FR-MAP-21)
		ByCategory      []CategoryAmount `json:"by_category"`
		ByDay           []DayAmount      `json:"by_day"`
		ByMember        []MemberAmount   `json:"by_member"`
	}
	CategoryAmount struct {
		Category string `json:"category"`
		Amount   int64  `json:"amount"`
	}
	DayAmount struct {
		Date   string `json:"date"`
		Amount int64  `json:"amount"`
	}
	MemberAmount struct {
		MemberID uuid.UUID `json:"member_id"`
		Amount   int64     `json:"amount"`
	}
	MyStats struct {
		Period           string            `json:"period"`
		Travel           Travel            `json:"travel"`
		TotalsByCurrency []CurrencyTotal   `json:"totals_by_currency"`
		Buckets          []Bucket          `json:"buckets"`
		ByCategory       []CategoryShare   `json:"by_category"`
		Trips            []TripPeriodStats `json:"trips"`
	}
	Travel struct {
		TripCount        int `json:"trip_count"`
		DayCount         int `json:"day_count"`
		DestinationCount int `json:"destination_count"`
		FavoriteCount    int `json:"favorite_count"`
	}
	CurrencyTotal struct {
		Currency  string `json:"currency"`
		TripCount int    `json:"trip_count"`
		MyPaid    int64  `json:"my_paid"`
		MyShare   int64  `json:"my_share"`
		TripTotal int64  `json:"trip_total"`
	}
	Bucket struct {
		Start    string `json:"start"`
		Currency string `json:"currency"`
		MyPaid   int64  `json:"my_paid"`
	}
	CategoryShare struct {
		Currency string `json:"currency"`
		Category string `json:"category"`
		MyShare  int64  `json:"my_share"`
	}
	TripPeriodStats struct {
		TripID          uuid.UUID `json:"trip_id"`
		Title           string    `json:"title"`
		Icon            string    `json:"icon"`
		Color           string    `json:"color"`
		IsFavorite      bool      `json:"is_favorite"`
		DaysInPeriod    int       `json:"days_in_period"`
		DestinationName *string   `json:"destination_name"`
		StartDate       *string   `json:"start_date"`
		EndDate         *string   `json:"end_date"`
		Timezone        string    `json:"timezone"`
		Status          string    `json:"status"`
		Archived        bool      `json:"archived"`
		BaseCurrency    string    `json:"base_currency"`
		MyPaid          int64     `json:"my_paid"`
		MyShare         int64     `json:"my_share"`
	}
)

// MyStatsInput: ?period=week|month|year &date=YYYY-MM-DD &week_start=mon…sun (default mon).
type MyStatsInput struct {
	Period, Date, WeekStart string
}

// GetSummary is the expense part of the Expenses tab (FR-EXP-24): totals in base currency and, per member,
// paid (Σ payers.amount_base) and share (Σ splits.amount_base) over every live expense including transfers,
// so paid − share is the member's expense balance (same rows as the ledger). Members: every active member,
// plus anyone else still in an expense; trip order (Owner first).
func (s *Service) GetSummary(ctx context.Context, actor auth.Actor, in TripRef) (ExpenseSummary, error) {
	out := ExpenseSummary{Members: []MemberSummary{}}
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.trips.AssertAccess(ctx, tx, actor, in.TripID, "trip.view")
		if err != nil {
			return err
		}
		out.Currency = a.BaseCurrency
		if err := tx.QueryRow(ctx, `SELECT
				coalesce(sum(amount_base) FILTER (WHERE kind = 'expense'), 0)::bigint,
				coalesce(sum(amount_base) FILTER (WHERE kind = 'transfer'), 0)::bigint
			FROM expense.expenses WHERE trip_id = $1 AND deleted_at IS NULL`, in.TripID).Scan(&out.TotalSpent, &out.TotalFund); err != nil {
			return err
		}
		totals, err := s.MemberTotals(ctx, tx, in.TripID)
		if err != nil {
			return err
		}
		ms, err := s.trips.SyncMembers(ctx, tx, in.TripID, nil)
		if err != nil {
			return err
		}
		active := 0
		for _, mb := range ms {
			isActive := mb.LeftAt == nil && mb.MergedIntoMemberID == nil
			if isActive {
				active++
			}
			if t, ok := totals[mb.ID]; ok || isActive {
				t.MemberID = mb.ID
				out.Members = append(out.Members, t)
			}
		}
		if active > 0 {
			out.AvgPerPerson = out.TotalSpent / int64(active) // floor (SCR-010)
		}
		return nil
	})
	return out, err
}

// MemberTotals returns, per member, paid (Σ payers.amount_base) and share (Σ splits.amount_base) over every
// live expense including transfers: the same rows as the ledger, so paid − share is the expense balance.
// Settlement reads it for balances (FR-SET-02).
func (s *Service) MemberTotals(ctx context.Context, tx pgx.Tx, tripID uuid.UUID) (map[uuid.UUID]MemberSummary, error) {
	rows, _ := tx.Query(ctx, `SELECT member_id, sum(paid)::bigint, sum(share)::bigint FROM (
			SELECT p.member_id, p.amount_base AS paid, 0 AS share FROM expense.expense_payers p
				JOIN expense.expenses e ON e.id = p.expense_id WHERE e.trip_id = $1 AND e.deleted_at IS NULL
			UNION ALL
			SELECT sp.member_id, 0, sp.amount_base FROM expense.expense_splits sp
				JOIN expense.expenses e ON e.id = sp.expense_id WHERE e.trip_id = $1 AND e.deleted_at IS NULL
		) x GROUP BY member_id`, tripID)
	totals := map[uuid.UUID]MemberSummary{}
	var m MemberSummary
	_, err := pgx.ForEachRow(rows, []any{&m.MemberID, &m.Paid, &m.Share}, func() error { totals[m.MemberID] = m; return nil })
	return totals, err
}

// MemberExpense is one live expense a member pays or shares, for the balance breakdown (FR-SET-03).
type MemberExpense struct {
	ExpenseID uuid.UUID `json:"expense_id"`
	Title     string    `json:"title"`
	SpentAt   time.Time `json:"spent_at"`
	Kind      string    `json:"kind"`
	Paid      int64     `json:"paid"`
	Share     int64     `json:"share"`
	Net       int64     `json:"net"`
}

// MemberExpenses lists the live expenses of the trip with the member in payers or splits, newest spent_at
// first (BalanceBreakdown.items).
func (s *Service) MemberExpenses(ctx context.Context, tx pgx.Tx, tripID, memberID uuid.UUID) ([]MemberExpense, error) {
	rows, _ := tx.Query(ctx, `SELECT e.id, e.title, e.spent_at, e.kind,
			coalesce((SELECT amount_base FROM expense.expense_payers WHERE expense_id = e.id AND member_id = $2), 0),
			coalesce((SELECT amount_base FROM expense.expense_splits WHERE expense_id = e.id AND member_id = $2), 0)
		FROM expense.expenses e WHERE e.trip_id = $1 AND e.deleted_at IS NULL AND (
			EXISTS (SELECT 1 FROM expense.expense_payers p WHERE p.expense_id = e.id AND p.member_id = $2)
			OR EXISTS (SELECT 1 FROM expense.expense_splits sp WHERE sp.expense_id = e.id AND sp.member_id = $2))
		ORDER BY e.spent_at DESC, e.id`, tripID, memberID)
	out := []MemberExpense{}
	var x MemberExpense
	_, err := pgx.ForEachRow(rows, []any{&x.ExpenseID, &x.Title, &x.SpentAt, &x.Kind, &x.Paid, &x.Share}, func() error {
		x.Net = x.Paid - x.Share
		out = append(out, x)
		return nil
	})
	return out, err
}

// GetStats is the trip's advanced stats (FR-EXP-22): kind = expense only, base currency; by day in the trip
// timezone (ascending), by category and by member paid (largest first). estimated_budget is set by the API
// adapter from Itinerary.
func (s *Service) GetStats(ctx context.Context, actor auth.Actor, in TripRef) (ExpenseStats, error) {
	out := ExpenseStats{ByCategory: []CategoryAmount{}, ByDay: []DayAmount{}, ByMember: []MemberAmount{}}
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.trips.AssertAccess(ctx, tx, actor, in.TripID, "trip.view")
		if err != nil {
			return err
		}
		t, err := s.trips.SyncTrip(ctx, tx, in.TripID, a.MemberID)
		if err != nil {
			return err
		}
		out.Currency = a.BaseCurrency
		loc := location(t.Timezone)
		rows, _ := tx.Query(ctx, `SELECT category, spent_at, amount_base FROM expense.expenses
			WHERE trip_id = $1 AND kind = 'expense' AND deleted_at IS NULL`, in.TripID)
		byCat, byDay := map[string]int64{}, map[string]int64{}
		var cat string
		var at time.Time
		var amount int64
		if _, err := pgx.ForEachRow(rows, []any{&cat, &at, &amount}, func() error {
			out.TotalSpent += amount
			byCat[cat] += amount
			byDay[at.In(loc).Format(time.DateOnly)] += amount
			return nil
		}); err != nil {
			return err
		}
		for c, v := range byCat {
			out.ByCategory = append(out.ByCategory, CategoryAmount{c, v})
		}
		slices.SortFunc(out.ByCategory, func(x, y CategoryAmount) int {
			return cmp.Or(cmp.Compare(y.Amount, x.Amount), cmp.Compare(x.Category, y.Category))
		})
		for d, v := range byDay {
			out.ByDay = append(out.ByDay, DayAmount{d, v})
		}
		slices.SortFunc(out.ByDay, func(x, y DayAmount) int { return cmp.Compare(x.Date, y.Date) })
		rows, _ = tx.Query(ctx, `SELECT p.member_id, sum(p.amount_base)::bigint FROM expense.expense_payers p
			JOIN expense.expenses e ON e.id = p.expense_id
			WHERE e.trip_id = $1 AND e.kind = 'expense' AND e.deleted_at IS NULL
			GROUP BY p.member_id ORDER BY 2 DESC, 1`, in.TripID)
		out.ByMember, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (MemberAmount, error) {
			var m MemberAmount
			return m, r.Scan(&m.MemberID, &m.Amount)
		})
		return err
	})
	return out, err
}

// GetMyStats is the cross-trip stats of the caller for one period (FR-EXP-25…29, FR-TRIP-17): every trip
// the user is an active member of (deleted / left excluded, archived and settled included); expenses of
// kind expense whose spent_at date in the trip timezone is in the period; totals per base currency, never
// converted. Travel ("trips gone on") = ongoing / settling / settled trips with a day in the period (an
// ongoing trip counts its days up to today). Trips list = trips with a day or an expense in the period,
// newest start first; days_in_period counts every day of the trip in the period.
func (s *Service) GetMyStats(ctx context.Context, actor auth.Actor, in MyStatsInput) (MyStats, error) {
	start, end, buckets, err := period(in)
	if err != nil {
		return MyStats{}, err
	}
	out := MyStats{Period: in.Period, TotalsByCurrency: []CurrencyTotal{}, Buckets: []Bucket{},
		ByCategory: []CategoryShare{}, Trips: []TripPeriodStats{}}
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		trips, err := s.trips.MemberTrips(ctx, tx, actor.UserID)
		if err != nil || len(trips) == 0 {
			return err
		}
		byID := map[uuid.UUID]trip.Trip{}
		tripIDs, memberIDs := make([]uuid.UUID, len(trips)), make([]uuid.UUID, len(trips))
		for i, t := range trips {
			byID[t.ID], tripIDs[i], memberIDs[i] = t, t.ID, t.Me.MemberID
		}

		// ±1 day around the period covers every timezone offset; the exact date is decided per trip below.
		rows, _ := tx.Query(ctx, `SELECT e.trip_id, e.category, e.spent_at, e.amount_base,
				coalesce((SELECT sum(p.amount_base) FROM expense.expense_payers p WHERE p.expense_id = e.id AND p.member_id = ANY($2)), 0)::bigint,
				coalesce((SELECT sum(sp.amount_base) FROM expense.expense_splits sp WHERE sp.expense_id = e.id AND sp.member_id = ANY($2)), 0)::bigint
			FROM expense.expenses e
			WHERE e.trip_id = ANY($1) AND e.kind = 'expense' AND e.deleted_at IS NULL AND e.spent_at >= $3 AND e.spent_at < $4`,
			tripIDs, memberIDs, start.AddDate(0, 0, -1), end.AddDate(0, 0, 1))
		type money struct{ paid, share, total int64 }
		perTrip := map[uuid.UUID]*money{}
		totals := map[string]*CurrencyTotal{}
		bucketPaid := map[[2]string]int64{} // (currency, bucket start)
		catShare := map[[2]string]int64{}   // (currency, category)
		var tid uuid.UUID
		var cat string
		var at time.Time
		var amount, paid, share int64
		if _, err := pgx.ForEachRow(rows, []any{&tid, &cat, &at, &amount, &paid, &share}, func() error {
			t := byID[tid]
			day := at.In(location(t.Timezone)).Format(time.DateOnly)
			if day < start.Format(time.DateOnly) || day >= end.Format(time.DateOnly) {
				return nil
			}
			m := perTrip[tid]
			if m == nil {
				m = &money{}
				perTrip[tid] = m
			}
			m.paid, m.share, m.total = m.paid+paid, m.share+share, m.total+amount
			bucketPaid[[2]string{t.BaseCurrency, buckets(day)}] += paid
			catShare[[2]string{t.BaseCurrency, cat}] += share
			return nil
		}); err != nil {
			return err
		}
		for id, m := range perTrip {
			cur := byID[id].BaseCurrency
			c := totals[cur]
			if c == nil {
				c = &CurrencyTotal{Currency: cur}
				totals[cur] = c
			}
			c.TripCount++
			c.MyPaid, c.MyShare, c.TripTotal = c.MyPaid+m.paid, c.MyShare+m.share, c.TripTotal+m.total
		}
		for _, c := range totals {
			out.TotalsByCurrency = append(out.TotalsByCurrency, *c)
			for _, b := range bucketStarts(in.Period, start, end) {
				out.Buckets = append(out.Buckets, Bucket{Start: b, Currency: c.Currency, MyPaid: bucketPaid[[2]string{c.Currency, b}]})
			}
		}
		slices.SortFunc(out.TotalsByCurrency, func(x, y CurrencyTotal) int { return cmp.Compare(x.Currency, y.Currency) })
		slices.SortFunc(out.Buckets, func(x, y Bucket) int {
			return cmp.Or(cmp.Compare(x.Currency, y.Currency), cmp.Compare(x.Start, y.Start))
		})
		for k, v := range catShare {
			if v > 0 {
				out.ByCategory = append(out.ByCategory, CategoryShare{Currency: k[0], Category: k[1], MyShare: v})
			}
		}
		slices.SortFunc(out.ByCategory, func(x, y CategoryShare) int {
			return cmp.Or(cmp.Compare(x.Currency, y.Currency), cmp.Compare(y.MyShare, x.MyShare), cmp.Compare(x.Category, y.Category))
		})

		destinations := map[string]bool{}
		from, to := start.Format(time.DateOnly), end.Format(time.DateOnly)
		for _, t := range trips {
			days, err := s.tripDays(ctx, tx, t)
			if err != nil {
				return err
			}
			inPeriod, gone := 0, 0
			today := time.Now().In(location(t.Timezone)).Format(time.DateOnly)
			for _, d := range days {
				if d >= from && d < to {
					inPeriod++
					if t.Status == "settling" || t.Status == "settled" || (t.Status == "ongoing" && d <= today) {
						gone++
					}
				}
			}
			if gone > 0 {
				out.Travel.TripCount++
				out.Travel.DayCount += gone
				if t.Me.IsFavorite {
					out.Travel.FavoriteCount++
				}
				if t.DestinationName != nil && strings.TrimSpace(*t.DestinationName) != "" {
					destinations[strings.ToLower(strings.TrimSpace(*t.DestinationName))] = true
				}
			}
			m := perTrip[t.ID]
			if inPeriod == 0 && m == nil {
				continue
			}
			row := TripPeriodStats{TripID: t.ID, Title: t.Title, Icon: t.Icon, Color: t.Color, IsFavorite: t.Me.IsFavorite,
				DaysInPeriod: inPeriod, DestinationName: t.DestinationName, StartDate: t.StartDate, EndDate: t.EndDate,
				Timezone: t.Timezone, Status: t.Status, Archived: t.ArchivedAt != nil, BaseCurrency: t.BaseCurrency}
			if m != nil {
				row.MyPaid, row.MyShare = m.paid, m.share
			}
			out.Trips = append(out.Trips, row)
		}
		out.Travel.DestinationCount = len(destinations)
		slices.SortFunc(out.Trips, func(x, y TripPeriodStats) int {
			return cmp.Or(cmp.Compare(deref(y.StartDate), deref(x.StartDate)), cmp.Compare(x.Title, y.Title))
		})
		return nil
	})
	return out, err
}

// tripDays: the trip's day dates from Itinerary, or start…end when TripDays is not wired.
func (s *Service) tripDays(ctx context.Context, tx pgx.Tx, t trip.Trip) ([]string, error) {
	if s.TripDays != nil {
		return s.TripDays(ctx, tx, t.ID)
	}
	if t.StartDate == nil {
		return nil, nil
	}
	end := t.StartDate
	if t.EndDate != nil {
		end = t.EndDate
	}
	d, _ := time.Parse(time.DateOnly, *t.StartDate)
	last, _ := time.Parse(time.DateOnly, *end)
	var out []string
	for ; !d.After(last); d = d.AddDate(0, 0, 1) {
		out = append(out, d.Format(time.DateOnly))
	}
	return out, nil
}

var weekdays = map[string]time.Weekday{"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday,
	"wed": time.Wednesday, "thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday}

// period returns [start, end) as UTC midnights and the function mapping a date to its bucket start
// (FR-EXP-26, FR-EXP-29): week = 7 days from week_start, month and year = calendar ones; buckets are days,
// or months for a year.
func period(in MyStatsInput) (time.Time, time.Time, func(string) string, error) {
	f := map[string]string{}
	d, err := time.Parse(time.DateOnly, in.Date)
	if err != nil {
		f["date"] = "must be YYYY-MM-DD"
	}
	if in.WeekStart == "" {
		in.WeekStart = "mon"
	}
	ws, ok := weekdays[in.WeekStart]
	if !ok {
		f["week_start"] = "must be mon, tue, wed, thu, fri, sat or sun"
	}
	if in.Period != "week" && in.Period != "month" && in.Period != "year" {
		f["period"] = "must be week, month or year"
	}
	if len(f) > 0 {
		return time.Time{}, time.Time{}, nil, apperr.Validation(f)
	}
	day := func(s string) string { return s }
	switch in.Period {
	case "week":
		start := d.AddDate(0, 0, -((int(d.Weekday()) - int(ws) + 7) % 7))
		return start, start.AddDate(0, 0, 7), day, nil
	case "month":
		start := time.Date(d.Year(), d.Month(), 1, 0, 0, 0, 0, time.UTC)
		return start, start.AddDate(0, 1, 0), day, nil
	default:
		start := time.Date(d.Year(), 1, 1, 0, 0, 0, 0, time.UTC)
		return start, start.AddDate(1, 0, 0), func(s string) string { return s[:8] + "01" }, nil
	}
}

func bucketStarts(p string, start, end time.Time) []string {
	var out []string
	step := func(t time.Time) time.Time { return t.AddDate(0, 0, 1) }
	if p == "year" {
		step = func(t time.Time) time.Time { return t.AddDate(0, 1, 0) }
	}
	for t := start; t.Before(end); t = step(t) {
		out = append(out, t.Format(time.DateOnly))
	}
	return out
}

func location(tz string) *time.Location {
	if loc, err := time.LoadLocation(tz); err == nil {
		return loc
	}
	return time.UTC
}
