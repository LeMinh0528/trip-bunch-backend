package trip

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/events"
)

// ── Members ──

const memberCols = `id, trip_id, user_id, display_name, role, claimed_at, joined_at, left_at, merged_into_member_id, version`

func scanMember(r pgx.CollectableRow) (Member, error) {
	var m Member
	err := r.Scan(&m.ID, &m.TripID, &m.UserID, &m.Nickname, &m.Role, &m.ClaimedAt, &m.JoinedAt, &m.LeftAt, &m.MergedIntoMemberID, &m.Version)
	m.IsPlaceholder = m.UserID == nil
	return m, err
}

// members loads rows (owner first, then joined_at) and fills DisplayName.
func (s *Service) members(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]Member, error) {
	rows, _ := tx.Query(ctx, `SELECT `+memberCols+` FROM trip.trip_members WHERE `+where+
		` ORDER BY trip_id, (role = 'owner') DESC, joined_at, id`, args...)
	ms, err := pgx.CollectRows(rows, scanMember)
	if err != nil {
		return nil, err
	}
	return ms, s.fillNames(ctx, tx, ms)
}

func (s *Service) member(ctx context.Context, tx pgx.Tx, id uuid.UUID) (Member, error) {
	ms, err := s.members(ctx, tx, `id = $1`, id)
	if err != nil {
		return Member{}, err
	}
	if len(ms) == 0 {
		return Member{}, apperr.New(apperr.NotFound, "member not found")
	}
	return ms[0], nil
}

// fillNames sets the shown name: nickname (placeholder name for a placeholder) → account name
// (BACKEND_CONTRACTS §1; deleted accounts come back labelled from user.DisplayNames).
func (s *Service) fillNames(ctx context.Context, tx pgx.Tx, ms []Member) error {
	var ids []uuid.UUID
	for _, m := range ms {
		if m.Nickname == nil && m.UserID != nil {
			ids = append(ids, *m.UserID)
		}
	}
	names := map[uuid.UUID]string{}
	if len(ids) > 0 {
		var err error
		if names, err = s.Users.DisplayNames(ctx, tx, ids); err != nil {
			return err
		}
	}
	for i, m := range ms {
		if m.Nickname != nil {
			ms[i].DisplayName = *m.Nickname
		} else if m.UserID != nil {
			ms[i].DisplayName = names[*m.UserID]
		}
	}
	return nil
}

func active(m Member) bool { return m.LeftAt == nil && m.MergedIntoMemberID == nil }

// checkFreeName enforces FR-MEM-04: name not equal (trimmed, case-insensitive) to the shown name of
// any other active member of the trip. except = the member being renamed (uuid.Nil for none).
func (s *Service) checkFreeName(ctx context.Context, tx pgx.Tx, tripID, except uuid.UUID, name string, field string) error {
	ms, err := s.members(ctx, tx, `trip_id = $1 AND left_at IS NULL AND merged_into_member_id IS NULL AND id <> $2`, tripID, except)
	if err != nil {
		return err
	}
	for _, m := range ms {
		if key(m.DisplayName) == key(name) {
			return apperr.Validation(map[string]string{field: "name already used in this trip"})
		}
	}
	return nil
}

// ── Trip view ──

const tripCols = `t.id, t.title, t.description, t.icon, t.color, t.start_date::text, t.end_date::text,
	t.destination_name, t.timezone, t.base_currency, t.status, t.created_at, t.updated_at, t.archived_at,
	t.deleted_at, t.version, t.chat_enabled, m.id, m.role, m.favorited_at`

func scanTrip(r pgx.CollectableRow) (Trip, error) {
	var t Trip
	err := r.Scan(&t.ID, &t.Title, &t.Description, &t.Icon, &t.Color, &t.StartDate, &t.EndDate,
		&t.DestinationName, &t.Timezone, &t.BaseCurrency, &t.Status, &t.CreatedAt, &t.UpdatedAt, &t.ArchivedAt,
		&t.DeletedAt, &t.Version, &t.ChatEnabled, &t.Me.MemberID, &t.Me.Role, &t.Me.FavoritedAt)
	t.Me.IsFavorite = t.Me.FavoritedAt != nil
	return t, err
}

// tripView returns the trip as the given member sees it.
func (s *Service) tripView(ctx context.Context, tx pgx.Tx, tripID, memberID uuid.UUID) (Trip, error) {
	rows, _ := tx.Query(ctx, `SELECT `+tripCols+`
		FROM trip.trips t JOIN trip.trip_members m ON m.trip_id = t.id
		WHERE t.id = $1 AND m.id = $2`, tripID, memberID)
	ts, err := pgx.CollectRows(rows, scanTrip)
	if err != nil {
		return Trip{}, err
	}
	if len(ts) == 0 {
		return Trip{}, errNotFound
	}
	return ts[0], s.fillPreviews(ctx, tx, ts)
}

// fillPreviews sets member_count and member_preview (≤ 3 active members, owner first, then joined_at;
// SCR-003 FR-16).
func (s *Service) fillPreviews(ctx context.Context, tx pgx.Tx, ts []Trip) error {
	if len(ts) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(ts))
	for i, t := range ts {
		ids[i] = t.ID
	}
	ms, err := s.members(ctx, tx, `trip_id = ANY($1) AND left_at IS NULL AND merged_into_member_id IS NULL`, ids)
	if err != nil {
		return err
	}
	byTrip := map[uuid.UUID][]Member{}
	for _, m := range ms {
		byTrip[m.TripID] = append(byTrip[m.TripID], m)
	}
	for i := range ts {
		list := byTrip[ts[i].ID]
		ts[i].MemberCount = len(list)
		ts[i].MemberPreview = []MemberPreview{}
		for _, m := range list[:min(3, len(list))] {
			ts[i].MemberPreview = append(ts[i].MemberPreview, MemberPreview{m.ID, m.DisplayName, m.IsPlaceholder})
		}
	}
	return nil
}

// ── Validation (Domain Requirements §2.4.0) ──

var (
	icons = []string{"plane", "car", "motorbike", "bus", "train", "ship", "bicycle", "cable_car",
		"beach", "island", "mountain", "snow", "forest", "lake", "desert", "countryside", "city", "temple", "castle",
		"amusement_park", "camping", "hiking", "backpack", "food", "coffee", "shopping", "diving", "fishing", "ski",
		"golf", "spa", "camera", "party", "birthday", "honeymoon", "family", "business", "graduation",
		"lunar_new_year", "christmas"}
	colors = []string{"red", "orange", "amber", "yellow", "lime", "green", "emerald", "teal", "cyan", "sky",
		"blue", "indigo", "violet", "purple", "fuchsia", "pink", "rose", "brown", "slate", "graphite"}
	currencyRe = regexp.MustCompile(`^[A-Z]{3}$`)
	// numeric(18,8): ≤ 10 integer digits, ≤ 8 decimals.
	rateRe = regexp.MustCompile(`^\d{1,10}(\.\d{1,8})?$`)
)

type fields map[string]string

func (f fields) err() error {
	if len(f) == 0 {
		return nil
	}
	return apperr.Validation(f)
}

// text trims and checks 1..max characters.
func (f fields) text(name, v string, max int) string {
	v = strings.TrimSpace(v)
	if n := utf8.RuneCountInString(v); n == 0 || n > max {
		f[name] = "must be 1-" + strconv.Itoa(max) + " characters"
	}
	return v
}

func (f fields) oneOf(name, v string, allowed []string) {
	if !slices.Contains(allowed, v) {
		f[name] = "unknown value"
	}
}

func (f fields) currency(name, v string) {
	if !currencyRe.MatchString(v) {
		f[name] = "must be an ISO 4217 code"
	}
}

func (f fields) date(name string, v *string) {
	if v == nil {
		return
	}
	if _, err := time.Parse(time.DateOnly, *v); err != nil {
		f[name] = "must be YYYY-MM-DD"
	}
}

// dates: end needs a start and end ≥ start (FR-TRIP-01). Strings compare as dates in this format.
func (f fields) dates(start, end *string) {
	f.date("start_date", start)
	f.date("end_date", end)
	if end != nil && (start == nil || *end < *start) {
		f["end_date"] = "needs start_date and must not be before it"
	}
}

// optText trims an optional text; empty after trim becomes nil.
func (f fields) optText(name string, v *string, max int) *string {
	if v == nil {
		return nil
	}
	t := strings.TrimSpace(*v)
	if t == "" {
		return nil
	}
	if utf8.RuneCountInString(t) > max {
		f[name] = "must be at most " + strconv.Itoa(max) + " characters"
	}
	return &t
}

// newJoinToken: 128-bit random, base64url without padding = 22 characters (FR-MEM-01).
func newJoinToken() string {
	b := make([]byte, 16)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (s *Service) joinURL(token string) JoinLink {
	return JoinLink{URL: s.PublicBaseURL + "/i/" + token}
}

func ptr[T any](v T) *T { return &v }

// publish puts a trip.* event on the River outbox in tx (History, BACKEND §5). actor nil = "Hệ thống".
func publish(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, typ string, actor *uuid.UUID, entity uuid.UUID, data map[string]any) error {
	return events.Publish(ctx, tx, events.Event{Type: typ, TripID: tripID, ActorMemberID: actor, EntityID: entity, Data: data})
}
