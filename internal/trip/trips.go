package trip

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/changelog"
	"tripbunch/backend/internal/platform/db"
)

// CreateTrip creates the trip, its Owner member, optional placeholders and the join link in one
// transaction (FR-TRIP-01, FR-MEM-01, FR-MEM-04). Idempotent on the client id (FR-SYNC-20): same id and
// same content → replay (created = false, 200); same id, other content or other user → 409 VERSION_CONFLICT.
func (s *Service) CreateTrip(ctx context.Context, actor auth.Actor, in CreateTripInput) (out TripCreated, created bool, err error) {
	f := fields{}
	if in.ID == uuid.Nil {
		f["id"] = "required"
	}
	in.Title = f.text("title", in.Title, 100)
	in.Description = f.text("description", in.Description, 2000)
	f.oneOf("icon", in.Icon, icons)
	f.oneOf("color", in.Color, colors)
	f.currency("base_currency", in.BaseCurrency)
	if _, err := time.LoadLocation(in.Timezone); err != nil || in.Timezone == "" {
		f["timezone"] = "must be an IANA timezone"
	}
	f.dates(in.StartDate, in.EndDate)
	in.DestinationName = f.optText("destination_name", in.DestinationName, 100)
	for i, p := range in.Placeholders {
		in.Placeholders[i] = f.text("placeholders", p, 50)
	}
	if err := f.err(); err != nil {
		return out, false, err
	}

	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		replay, err := s.createReplay(ctx, tx, actor, in)
		if err != nil || replay != nil {
			if replay != nil {
				out = *replay
			}
			return err
		}

		// FR-MEM-04 on the placeholders: unique among themselves and against the Owner's account name.
		names, err := s.Users.DisplayNames(ctx, tx, []uuid.UUID{actor.UserID})
		if err != nil {
			return err
		}
		taken := map[string]bool{key(names[actor.UserID]): true}
		for _, p := range in.Placeholders {
			if taken[key(p)] {
				return apperr.Validation(map[string]string{"placeholders": "name already used in this trip: " + p})
			}
			taken[key(p)] = true
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO trip.trips (id, title, description, icon, color, start_date, end_date, destination_name, timezone, base_currency)
			VALUES ($1, $2, $3, $4, $5, $6::date, $7::date, $8, $9, $10)`,
			in.ID, in.Title, in.Description, in.Icon, in.Color, in.StartDate, in.EndDate, in.DestinationName, in.Timezone, in.BaseCurrency); err != nil {
			return err
		}
		if err := changelog.Append(ctx, tx, in.ID, "trips", in.ID, "upsert", ptr(1)); err != nil {
			return err
		}
		owner := uuid.Must(uuid.NewV7())
		if err := insertMember(ctx, tx, in.ID, owner, &actor.UserID, nil, "owner"); err != nil {
			return err
		}
		for _, p := range in.Placeholders {
			id := uuid.Must(uuid.NewV7())
			if err := insertMember(ctx, tx, in.ID, id, nil, &p, "participant"); err != nil {
				return err
			}
			if err := publish(ctx, tx, in.ID, "trip.member.placeholder_added", &owner, id, map[string]any{"member_id": id, "name": p}); err != nil {
				return err
			}
		}
		token := newJoinToken()
		if _, err := tx.Exec(ctx, `INSERT INTO trip.trip_join_links (trip_id, token, created_by_member_id) VALUES ($1, $2, $3)`,
			in.ID, token, owner); err != nil {
			return err
		}
		// trip.trip.created → Itinerary generates trip_days (FR-TRIP-02).
		if in.StartDate != nil && s.DatesChanged != nil {
			if _, err := s.DatesChanged(ctx, tx, in.ID, in.StartDate, in.EndDate); err != nil {
				return err
			}
		}
		out, err = s.createdView(ctx, tx, in.ID, owner, token)
		created = true
		return err
	})
	return out, created, err
}

// createReplay returns the stored trip when in.ID already exists (FR-SYNC-20), nil when it is new.
func (s *Service) createReplay(ctx context.Context, tx pgx.Tx, actor auth.Actor, in CreateTripInput) (*TripCreated, error) {
	var t struct {
		Title, Description, Icon, Color, Timezone, BaseCurrency string
		Start, End, Destination                                 *string
		OwnerUser                                               *uuid.UUID
		OwnerMember                                             uuid.UUID
		Token                                                   string
		Deleted                                                 bool
	}
	err := tx.QueryRow(ctx, `
		SELECT t.title, t.description, t.icon, t.color, t.timezone, t.base_currency, t.start_date::text, t.end_date::text,
			t.destination_name, m.user_id, m.id, l.token, t.deleted_at IS NOT NULL
		FROM trip.trips t
		JOIN trip.trip_join_links l ON l.trip_id = t.id
		JOIN trip.trip_members m ON m.id = l.created_by_member_id
		WHERE t.id = $1`, in.ID).Scan(&t.Title, &t.Description, &t.Icon, &t.Color, &t.Timezone, &t.BaseCurrency,
		&t.Start, &t.End, &t.Destination, &t.OwnerUser, &t.OwnerMember, &t.Token, &t.Deleted)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	same := !t.Deleted && t.OwnerUser != nil && *t.OwnerUser == actor.UserID &&
		t.Title == in.Title && t.Description == in.Description && t.Icon == in.Icon && t.Color == in.Color &&
		t.Timezone == in.Timezone && t.BaseCurrency == in.BaseCurrency &&
		eq(t.Start, in.StartDate) && eq(t.End, in.EndDate) && eq(t.Destination, in.DestinationName)
	if !same {
		return nil, apperr.New(apperr.VersionConflict, "a different trip already uses this id")
	}
	out, err := s.createdView(ctx, tx, in.ID, t.OwnerMember, t.Token)
	return &out, err
}

func eq(a, b *string) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

func (s *Service) createdView(ctx context.Context, tx pgx.Tx, tripID, owner uuid.UUID, token string) (TripCreated, error) {
	t, err := s.tripView(ctx, tx, tripID, owner)
	if err != nil {
		return TripCreated{}, err
	}
	ms, err := s.members(ctx, tx, `trip_id = $1`, tripID)
	return TripCreated{Trip: t, Members: ms, JoinLink: s.joinURL(token)}, err
}

func insertMember(ctx context.Context, tx pgx.Tx, tripID, id uuid.UUID, userID *uuid.UUID, name *string, role string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO trip.trip_members (id, trip_id, user_id, display_name, role) VALUES ($1, $2, $3, $4, $5)`,
		id, tripID, userID, name, role); err != nil {
		return err
	}
	return changelog.Append(ctx, tx, tripID, "trip_members", id, "upsert", ptr(1))
}

// groupSQL classifies a trip for SCR-003 (FR-TRIP-04), "today" in the trip's timezone. Precedence:
// settling/settled → past; ongoing → ongoing; planning without start or starting later → upcoming;
// ended (end < today) → past; else (today within the dates, or started without end) → ongoing.
const groupSQL = `CASE
	WHEN t.status IN ('settling', 'settled') THEN 'past'
	WHEN t.status = 'ongoing' THEN 'ongoing'
	WHEN t.start_date IS NULL OR t.start_date > (now() AT TIME ZONE t.timezone)::date THEN 'upcoming'
	WHEN t.end_date < (now() AT TIME ZONE t.timezone)::date THEN 'past'
	ELSE 'ongoing' END`

// ListTrips lists the caller's trips (active member, not deleted). archived=true → archived only, newest
// archive first; favorite=true → favorites (archived included, AC-TRIP-30), newest first; else
// non-archived, optionally one group: ongoing by start, upcoming by start (no date last), past by end
// descending. ponytail: offset cursor ("50"); switch to keyset if lists grow past a few hundred trips.
func (s *Service) ListTrips(ctx context.Context, actor auth.Actor, in ListTripsInput) (TripPage, error) {
	switch in.Group {
	case "", "ongoing", "upcoming", "past":
	default:
		return TripPage{}, apperr.Validation(map[string]string{"group": "must be ongoing, upcoming or past"})
	}
	limit := in.Limit
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 200 {
		return TripPage{}, apperr.Validation(map[string]string{"limit": "must be 1-200"})
	}
	offset := 0
	if in.Cursor != "" {
		n, err := strconv.Atoi(in.Cursor)
		if err != nil || n < 0 {
			return TripPage{}, apperr.Validation(map[string]string{"cursor": "invalid"})
		}
		offset = n
	}

	where := `t.deleted_at IS NULL AND m.user_id = $1 AND m.left_at IS NULL`
	order := `t.created_at DESC`
	args := []any{actor.UserID}
	switch {
	case in.Favorite:
		where += ` AND m.favorited_at IS NOT NULL`
		order = `m.favorited_at DESC`
	case in.Archived:
		where += ` AND t.archived_at IS NOT NULL`
		order = `t.archived_at DESC`
	default:
		where += ` AND t.archived_at IS NULL`
		if in.Group != "" {
			args = append(args, in.Group)
			where += ` AND ` + groupSQL + ` = $2`
			order = map[string]string{
				"ongoing":  `t.start_date NULLS LAST, t.created_at`,
				"upcoming": `t.start_date NULLS LAST, t.created_at`,
				"past":     `COALESCE(t.end_date, t.start_date) DESC NULLS LAST, t.created_at DESC`,
			}[in.Group]
		}
	}
	args = append(args, limit+1, offset)
	n := strconv.Itoa(len(args))
	q := `SELECT ` + tripCols + ` FROM trip.trips t JOIN trip.trip_members m ON m.trip_id = t.id
		WHERE ` + where + ` ORDER BY ` + order + `, t.id LIMIT $` + strconv.Itoa(len(args)-1) + ` OFFSET $` + n

	var page TripPage
	err := s.read(ctx, func(tx pgx.Tx) error {
		rows, _ := tx.Query(ctx, q, args...)
		ts, err := pgx.CollectRows(rows, scanTrip)
		if err != nil {
			return err
		}
		if len(ts) > limit {
			ts = ts[:limit]
			page.NextCursor = ptr(strconv.Itoa(offset + limit))
		}
		page.Items = ts
		return s.fillPreviews(ctx, tx, page.Items)
	})
	if page.Items == nil {
		page.Items = []Trip{}
	}
	return page, err
}

func (s *Service) GetTrip(ctx context.Context, actor auth.Actor, in TripRef) (Trip, error) {
	var out Trip
	err := s.read(ctx, func(tx pgx.Tx) error {
		a, err := s.assertCan(ctx, tx, actor, in.TripID, "trip.view")
		if err != nil {
			return err
		}
		out, err = s.tripView(ctx, tx, in.TripID, a.MemberID)
		return err
	})
	return out, err
}

// UpdateTrip: Owner edits (FR-TRIP-11). archived / settled → 409 TRIP_LOCKED (from AssertCan); dates in
// settling → 409 TRIP_LOCKED; base_currency once expenses exist → 422 via BaseCurrencyGuard (FR-TRIP-03).
func (s *Service) UpdateTrip(ctx context.Context, actor auth.Actor, in UpdateTripInput) (TripUpdated, error) {
	var out TripUpdated
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.assertCan(ctx, tx, actor, in.TripID, "trip.edit")
		if err != nil {
			return err
		}
		cur, err := s.tripView(ctx, tx, in.TripID, a.MemberID)
		if err != nil {
			return err
		}
		if in.Version != cur.Version {
			return &apperr.Error{Code: apperr.VersionConflict, Message: "trip changed on the server", Details: map[string]any{"current": cur}}
		}

		f := fields{}
		next := cur
		if in.Title.Set {
			next.Title = f.text("title", deref(in.Title.Val), 100)
		}
		if in.Description.Set {
			next.Description = f.text("description", deref(in.Description.Val), 2000)
		}
		if in.Icon.Set {
			next.Icon = deref(in.Icon.Val)
			f.oneOf("icon", next.Icon, icons)
		}
		if in.Color.Set {
			next.Color = deref(in.Color.Val)
			f.oneOf("color", next.Color, colors)
		}
		if in.BaseCurrency.Set {
			next.BaseCurrency = deref(in.BaseCurrency.Val)
			f.currency("base_currency", next.BaseCurrency)
		}
		if in.DestinationName.Set {
			next.DestinationName = f.optText("destination_name", in.DestinationName.Val, 100)
		}
		if in.StartDate.Set {
			next.StartDate = in.StartDate.Val
		}
		if in.EndDate.Set {
			next.EndDate = in.EndDate.Val
		}
		f.dates(next.StartDate, next.EndDate)
		if err := f.err(); err != nil {
			return err
		}

		datesChanged := !eq(next.StartDate, cur.StartDate) || !eq(next.EndDate, cur.EndDate)
		if datesChanged && cur.Status == "settling" {
			return apperr.New(apperr.TripLocked, "dates cannot change while settling")
		}
		if next.BaseCurrency != cur.BaseCurrency && s.BaseCurrency != nil {
			if err := s.BaseCurrency.CheckBaseCurrencyChange(ctx, tx, in.TripID); err != nil {
				return err
			}
		}

		var version int
		if err := tx.QueryRow(ctx, `
			UPDATE trip.trips SET title = $2, description = $3, icon = $4, color = $5, base_currency = $6,
				destination_name = $7, start_date = $8::date, end_date = $9::date, updated_at = now(), version = version + 1
			WHERE id = $1 RETURNING version`,
			in.TripID, next.Title, next.Description, next.Icon, next.Color, next.BaseCurrency,
			next.DestinationName, next.StartDate, next.EndDate).Scan(&version); err != nil {
			return err
		}
		if err := changelog.Append(ctx, tx, in.TripID, "trips", in.TripID, "upsert", &version); err != nil {
			return err
		}
		out.MovedToWishlist = []uuid.UUID{}
		if datesChanged && s.DatesChanged != nil {
			moved, err := s.DatesChanged(ctx, tx, in.TripID, next.StartDate, next.EndDate)
			if err != nil {
				return err
			}
			if moved != nil {
				out.MovedToWishlist = moved
			}
		}
		if changed := tripChanges(cur, next); len(changed) > 0 {
			if err := publish(ctx, tx, in.TripID, "trip.trip.updated", &a.MemberID, in.TripID, map[string]any{"changed": changed}); err != nil {
				return err
			}
		}
		out.Trip, err = s.tripView(ctx, tx, in.TripID, a.MemberID)
		return err
	})
	return out, err
}

// tripChanges: {field: {before, after}} of the fields History shows (trip.updated, §12.2).
func tripChanges(a, b Trip) map[string]any {
	out := map[string]any{}
	add := func(name string, x, y any) {
		if x != y {
			out[name] = map[string]any{"before": x, "after": y}
		}
	}
	add("title", a.Title, b.Title)
	add("description", a.Description, b.Description)
	add("icon", a.Icon, b.Icon)
	add("color", a.Color, b.Color)
	add("base_currency", a.BaseCurrency, b.BaseCurrency)
	add("destination_name", deref(a.DestinationName), deref(b.DestinationName))
	add("start_date", deref(a.StartDate), deref(b.StartDate))
	add("end_date", deref(a.EndDate), deref(b.EndDate))
	return out
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// DeleteTrip: Owner hides the trip for everyone, for good (FR-TRIP-12). deleted_at is the sync tombstone;
// pending join requests are cancelled (FR-MEM-16).
func (s *Service) DeleteTrip(ctx context.Context, actor auth.Actor, in TripRef) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.assertCan(ctx, tx, actor, in.TripID, "trip.delete")
		if err != nil {
			return err
		}
		return s.softDelete(ctx, tx, in.TripID, &a.MemberID)
	})
}

// softDelete sets the tombstone, cancels pending join requests and publishes trip.trip.deleted (actor nil =
// "Hệ thống", e.g. the guest cleanup of FR-USER-15).
func (s *Service) softDelete(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, actor *uuid.UUID) error {
	if err := publish(ctx, tx, tripID, "trip.trip.deleted", actor, tripID, nil); err != nil {
		return err
	}
	var version int
	if err := tx.QueryRow(ctx, `UPDATE trip.trips SET deleted_at = now(), updated_at = now(), version = version + 1
		WHERE id = $1 RETURNING version`, tripID).Scan(&version); err != nil {
		return err
	}
	if err := cancelPendingRequests(ctx, tx, tripID); err != nil {
		return err
	}
	return changelog.Append(ctx, tx, tripID, "trips", tripID, "delete", &version)
}

func cancelPendingRequests(ctx context.Context, tx pgx.Tx, tripID uuid.UUID) error {
	_, err := tx.Exec(ctx, `UPDATE trip.join_requests SET status = 'cancelled', decided_at = now()
		WHERE trip_id = $1 AND status = 'pending'`, tripID)
	return err
}

// FavoriteTrip / UnfavoriteTrip: per member, idempotent (FR-TRIP-18). Synced to the caller's other
// devices as a trips change (entity_id = trip, version = trips.version, schema.sql platform note).
func (s *Service) FavoriteTrip(ctx context.Context, actor auth.Actor, in TripRef) error {
	return s.setFavorite(ctx, actor, in.TripID, `COALESCE(favorited_at, now())`)
}

func (s *Service) UnfavoriteTrip(ctx context.Context, actor auth.Actor, in TripRef) error {
	return s.setFavorite(ctx, actor, in.TripID, `NULL`)
}

func (s *Service) setFavorite(ctx context.Context, actor auth.Actor, tripID uuid.UUID, value string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.assertCan(ctx, tx, actor, tripID, "trip.favorite")
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE trip.trip_members SET favorited_at = `+value+`, updated_at = now()
			WHERE id = $1 AND favorited_at IS DISTINCT FROM `+value, a.MemberID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return changelog.Append(ctx, tx, tripID, "trips", tripID, "upsert", &a.Version)
	})
}

// ArchiveTrip / UnarchiveTrip: Owner, any status (FR-TRIP-08). Archive cancels pending join requests
// (FR-MEM-16). Already in that state → 409 INVALID_TRANSITION.
func (s *Service) ArchiveTrip(ctx context.Context, actor auth.Actor, in TripRef) (Trip, error) {
	return s.setArchived(ctx, actor, in.TripID, true)
}

func (s *Service) UnarchiveTrip(ctx context.Context, actor auth.Actor, in TripRef) (Trip, error) {
	return s.setArchived(ctx, actor, in.TripID, false)
}

func (s *Service) setArchived(ctx context.Context, actor auth.Actor, tripID uuid.UUID, archive bool) (Trip, error) {
	var out Trip
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.assertCan(ctx, tx, actor, tripID, "trip.archive")
		if err != nil {
			return err
		}
		if a.Archived == archive {
			to := map[bool]string{true: "archived", false: "unarchived"}[archive]
			return &apperr.Error{Code: apperr.InvalidTransition, Message: "trip is already " + to, Details: map[string]any{"to_status": to}}
		}
		value := `NULL`
		if archive {
			value = `now()`
		}
		var version int
		if err := tx.QueryRow(ctx, `UPDATE trip.trips SET archived_at = `+value+`, updated_at = now(), version = version + 1
			WHERE id = $1 RETURNING version`, tripID).Scan(&version); err != nil {
			return err
		}
		if archive {
			if err := cancelPendingRequests(ctx, tx, tripID); err != nil {
				return err
			}
			if s.Archived != nil {
				if err := s.Archived(ctx, tx, tripID); err != nil {
					return err
				}
			}
		}
		if err := changelog.Append(ctx, tx, tripID, "trips", tripID, "upsert", &version); err != nil {
			return err
		}
		if err := publish(ctx, tx, tripID, "trip.trip."+map[bool]string{true: "archived", false: "unarchived"}[archive], &a.MemberID, tripID, nil); err != nil {
			return err
		}
		out, err = s.tripView(ctx, tx, tripID, a.MemberID)
		return err
	})
	return out, err
}

// SetChat: Owner turns the group chat on / off (FR-CHAT-13, CHAT.md §6.1), until the trip is archived; any status.
// Same value → the trip unchanged, nothing written. Not in History (R13); off keeps the messages (R6).
func (s *Service) SetChat(ctx context.Context, actor auth.Actor, in SetChatInput) (Trip, error) {
	var out Trip
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.assertCan(ctx, tx, actor, in.TripID, "chat.toggle")
		if err != nil {
			return err
		}
		if a.ChatEnabled != in.Enabled {
			var version int
			if err := tx.QueryRow(ctx, `UPDATE trip.trips SET chat_enabled = $2, updated_at = now(), version = version + 1
				WHERE id = $1 RETURNING version`, in.TripID, in.Enabled).Scan(&version); err != nil {
				return err
			}
			if err := changelog.Append(ctx, tx, in.TripID, "trips", in.TripID, "upsert", &version); err != nil {
				return err
			}
		}
		out, err = s.tripView(ctx, tx, in.TripID, a.MemberID)
		return err
	})
	return out, err
}

// StartTrip: Owner, planning → ongoing (FR-TRIP-05). No start_date → today in the trip's timezone and
// Itinerary creates the first day (FR-TRIP-02, AC-TRIP-35).
func (s *Service) StartTrip(ctx context.Context, actor auth.Actor, in TripRef) (Trip, error) {
	var out Trip
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.assertCan(ctx, tx, actor, in.TripID, "trip.transition")
		if err != nil {
			return err
		}
		if a.Status != "planning" {
			return s.invalidTransition(ctx, tx, in.TripID, a.Status)
		}
		var start, end *string
		var version int
		if err := tx.QueryRow(ctx, `
			UPDATE trip.trips SET status = 'ongoing',
				start_date = COALESCE(start_date, (now() AT TIME ZONE timezone)::date),
				updated_at = now(), version = version + 1
			WHERE id = $1 RETURNING start_date::text, end_date::text, version`, in.TripID).Scan(&start, &end, &version); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO trip.trip_status_history (trip_id, from_status, to_status, actor_member_id)
			VALUES ($1, 'planning', 'ongoing', $2)`, in.TripID, a.MemberID); err != nil {
			return err
		}
		if err := publish(ctx, tx, in.TripID, "trip.trip.status_changed", &a.MemberID, in.TripID,
			map[string]any{"from": "planning", "to": "ongoing"}); err != nil {
			return err
		}
		if err := changelog.Append(ctx, tx, in.TripID, "trips", in.TripID, "upsert", &version); err != nil {
			return err
		}
		if s.DatesChanged != nil {
			if _, err := s.DatesChanged(ctx, tx, in.TripID, start, end); err != nil {
				return err
			}
		}
		out, err = s.tripView(ctx, tx, in.TripID, a.MemberID)
		return err
	})
	return out, err
}

// invalidTransition builds 409 INVALID_TRANSITION with InvalidTransitionDetails: who made the last status
// change and the current status, for "{name} đã … trên máy khác trước bạn" (SCR-022 FR-21).
func (s *Service) invalidTransition(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, status string) error {
	details := map[string]any{"to_status": status}
	var actor *uuid.UUID
	err := tx.QueryRow(ctx, `SELECT actor_member_id FROM trip.trip_status_history
		WHERE trip_id = $1 ORDER BY at DESC, id DESC LIMIT 1`, tripID).Scan(&actor)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if actor != nil {
		m, err := s.member(ctx, tx, *actor)
		if err != nil {
			return err
		}
		details["actor_member_id"], details["actor_display_name"] = m.ID, m.DisplayName
	}
	return &apperr.Error{Code: apperr.InvalidTransition, Message: "trip is " + status, Details: details}
}

// EndTrip: Owner, planning | ongoing → settling (FR-TRIP-06). Settlement freezes the plan in the same
// transaction (FR-SET-10); when every balance is already 0 the trip goes on to settled (FR-SET-12).
func (s *Service) EndTrip(ctx context.Context, actor auth.Actor, in TripRef) (Trip, error) {
	return s.transition(ctx, actor, in.TripID, func(status string) (string, bool) {
		return "settling", status == "planning" || status == "ongoing"
	})
}

// ReopenTrip: Owner, settling → ongoing (pending settlements cancelled, FR-SET-11) or settled → settling
// (plan and paid kept, FR-SET-15). Archived → TRIP_LOCKED through the action lock (FR-TRIP-07).
func (s *Service) ReopenTrip(ctx context.Context, actor auth.Actor, in TripRef) (Trip, error) {
	return s.transition(ctx, actor, in.TripID, func(status string) (string, bool) {
		switch status {
		case "settling":
			return "ongoing", true
		case "settled":
			return "settling", true
		}
		return "", false
	})
}

func (s *Service) transition(ctx context.Context, actor auth.Actor, tripID uuid.UUID, next func(string) (string, bool)) (Trip, error) {
	var out Trip
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		a, err := s.assertCan(ctx, tx, actor, tripID, "trip.transition")
		if err != nil {
			return err
		}
		to, ok := next(a.Status)
		if !ok {
			return s.invalidTransition(ctx, tx, tripID, a.Status)
		}
		if err := setStatus(ctx, tx, tripID, a.Status, to, &a.MemberID); err != nil {
			return err
		}
		if s.StatusChanged != nil {
			allPaid, err := s.StatusChanged(ctx, tx, tripID, a.Status, to)
			if err != nil {
				return err
			}
			if allPaid {
				if err := s.PlanAllPaid(ctx, tx, tripID); err != nil {
					return err
				}
			}
		}
		out, err = s.tripView(ctx, tx, tripID, a.MemberID)
		return err
	})
	return out, err
}

// PlanAllPaid is Trip's synchronous handler of settlement.plan.all_paid (FR-SET-12, FR-SET-26): settling →
// settled, done by "Hệ thống" (no actor).
func (s *Service) PlanAllPaid(ctx context.Context, tx pgx.Tx, tripID uuid.UUID) error {
	return setStatus(ctx, tx, tripID, "settling", "settled", nil)
}

// setStatus writes the status, its history row and the change_log row.
func setStatus(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, from, to string, actor *uuid.UUID) error {
	var version int
	if err := tx.QueryRow(ctx, `UPDATE trip.trips SET status = $2, updated_at = now(), version = version + 1
		WHERE id = $1 RETURNING version`, tripID, to).Scan(&version); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO trip.trip_status_history (trip_id, from_status, to_status, actor_member_id)
		VALUES ($1, $2, $3, $4)`, tripID, from, to, actor); err != nil {
		return err
	}
	if err := publish(ctx, tx, tripID, "trip.trip.status_changed", actor, tripID, map[string]any{"from": from, "to": to}); err != nil {
		return err
	}
	return changelog.Append(ctx, tx, tripID, "trips", tripID, "upsert", &version)
}
