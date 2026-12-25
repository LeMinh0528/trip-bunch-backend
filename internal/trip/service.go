// Package trip is the Trip domain (Domain Requirements §2): trip lifecycle, members, join
// links and requests, fx rates. Other domains import trip (never the reverse, BACKEND §2.2).
//
// Real: AssertCan, trips (create, list, get, update, delete, favorite, archive, start), members
// (list, placeholder, nickname, remove, leave, transfer owner, unassign), join link and requests,
// fx rates, end / reopen and merge placeholder (Settlement / Expense react through StatusChanged and
// MemberMerged). Queries are inline pgx until sqlc
// lands (BACKEND §1); request types mirror the openapi schemas until oapi-codegen (ADR-004).
package trip

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/db"
	"tripbunch/backend/internal/user"
)

// Ports (BACKEND §2.2): declared here, implemented by the lower domain, wired in cmd/server.
// The only interfaces allowed in the domains.

// MemberRemovalGuard is implemented by settlement: a member with a non-zero balance cannot be
// removed → 409 MEMBER_HAS_BALANCE (FR-MEM-06).
type MemberRemovalGuard interface {
	CheckMemberRemoval(ctx context.Context, tx pgx.Tx, tripID, memberID uuid.UUID) error
}

// BaseCurrencyGuard is implemented by expense: base_currency cannot change once the trip has
// expenses (FR-TRIP-03).
type BaseCurrencyGuard interface {
	CheckBaseCurrencyChange(ctx context.Context, tx pgx.Tx, tripID uuid.UUID) error
}

// DatesChangedFunc is Itinerary's synchronous handler of trip.trip.dates_changed (BACKEND_CONTRACTS
// §2.7): maps trip_days to the new range by order and returns the places moved to the Wishlist.
type DatesChangedFunc func(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, start, end *string) ([]uuid.UUID, error)

// StatusChangedFunc is Settlement's synchronous handler of trip.trip.status_changed (FR-SET-10/11/15), run in
// the transition's transaction. allPaid = every balance is already 0 on entering settling (FR-SET-12).
type StatusChangedFunc func(ctx context.Context, tx pgx.Tx, tripID uuid.UUID, from, to string) (allPaid bool, err error)

// MemberMergedFunc runs the Expense and Settlement handlers of trip.member.merged {from, to} in the merge
// transaction (BR-EXP-03, BR-SET-04).
type MemberMergedFunc func(ctx context.Context, tx pgx.Tx, tripID, from, to, actor uuid.UUID) error

// ArchivedFunc is Chat's synchronous handler of trip.trip.archived (BR-CHAT-04): deletes the trip's messages in
// the archive transaction; an error rolls the archive back.
type ArchivedFunc func(ctx context.Context, tx pgx.Tx, tripID uuid.UUID) error

type Service struct {
	pool *pgxpool.Pool

	// Set by cmd/server after the lower domains exist.
	MemberRemoval MemberRemovalGuard
	BaseCurrency  BaseCurrencyGuard
	// itinerary.Service.DatesChanged (cmd/server); nil in tests that need no trip_days.
	DatesChanged DatesChangedFunc
	// settlement.Service.StatusChanged and the expense + settlement merge handlers (cmd/server).
	StatusChanged StatusChangedFunc
	MemberMerged  MemberMergedFunc
	// chat.Service.DeleteAll (cmd/server); nil in tests without chat.
	Archived ArchivedFunc

	// Account names (Trip → User is the allowed direction, BACKEND §2.2).
	Users *user.Service
	// https://tripbunchapp.com in prod: join link = PublicBaseURL + "/i/" + token (FR-MEM-01).
	PublicBaseURL string
}

func NewService(pool *pgxpool.Pool) *Service { return &Service{pool: pool} }

// Response types (openapi schemas).
type (
	Trip struct {
		ID              uuid.UUID       `json:"id"`
		Title           string          `json:"title"`
		Description     string          `json:"description"`
		Icon            string          `json:"icon"`
		Color           string          `json:"color"`
		StartDate       *string         `json:"start_date"`
		EndDate         *string         `json:"end_date"`
		DestinationName *string         `json:"destination_name"`
		Timezone        string          `json:"timezone"`
		BaseCurrency    string          `json:"base_currency"`
		Status          string          `json:"status"`
		MemberCount     int             `json:"member_count"`
		MemberPreview   []MemberPreview `json:"member_preview"`
		CreatedAt       time.Time       `json:"created_at"`
		UpdatedAt       time.Time       `json:"updated_at"`
		ArchivedAt      *time.Time      `json:"archived_at"`
		DeletedAt       *time.Time      `json:"deleted_at"`
		Version         int             `json:"version"`
		ChatEnabled     bool            `json:"chat_enabled"`
		Me              TripMe          `json:"me"`
	}
	TripMe struct {
		MemberID    uuid.UUID  `json:"member_id"`
		Role        string     `json:"role"`
		IsFavorite  bool       `json:"is_favorite"`
		FavoritedAt *time.Time `json:"favorited_at"`
	}
	MemberPreview struct {
		MemberID      uuid.UUID `json:"member_id"`
		DisplayName   string    `json:"display_name"`
		IsPlaceholder bool      `json:"is_placeholder"`
	}
	TripPage struct {
		Items      []Trip  `json:"items"`
		NextCursor *string `json:"next_cursor"`
	}
	TripCreated struct {
		Trip     Trip     `json:"trip"`
		Members  []Member `json:"members"`
		JoinLink JoinLink `json:"join_link"`
	}
	TripUpdated struct {
		Trip
		MovedToWishlist []uuid.UUID `json:"moved_to_wishlist"`
	}
	TripFxRates struct {
		Items []TripFxRate `json:"items"`
	}
	TripFxRate struct {
		Currency          string    `json:"currency"`
		RateToBase        string    `json:"rate_to_base"`
		UpdatedByMemberID uuid.UUID `json:"updated_by_member_id"`
		UpdatedAt         time.Time `json:"updated_at"`
	}
	FxReference struct {
		AsOf  string            `json:"as_of"`
		Rates map[string]string `json:"rates"`
	}
	Member struct {
		ID                 uuid.UUID  `json:"id"`
		TripID             uuid.UUID  `json:"trip_id"`
		UserID             *uuid.UUID `json:"user_id"`
		DisplayName        string     `json:"display_name"`
		Nickname           *string    `json:"nickname"`
		Role               string     `json:"role"`
		IsPlaceholder      bool       `json:"is_placeholder"`
		ClaimedAt          *time.Time `json:"claimed_at"`
		JoinedAt           time.Time  `json:"joined_at"`
		LeftAt             *time.Time `json:"left_at"`
		MergedIntoMemberID *uuid.UUID `json:"merged_into_member_id"`
		Version            int        `json:"version"`
	}
	MemberList struct {
		Items []Member `json:"items"`
	}
	JoinLink struct {
		URL string `json:"url"`
	}
	JoinPreview struct {
		Trip             JoinPreviewTrip   `json:"trip"`
		OwnerName        string            `json:"owner_name"`
		OpenPlaceholders []OpenPlaceholder `json:"open_placeholders"`
		MyRequest        *JoinRequest      `json:"my_request"`
		IsMember         bool              `json:"is_member"`
	}
	JoinPreviewTrip struct {
		ID        uuid.UUID `json:"id"`
		Title     string    `json:"title"`
		Icon      string    `json:"icon"`
		Color     string    `json:"color"`
		StartDate *string   `json:"start_date"`
		EndDate   *string   `json:"end_date"`
		Archived  bool      `json:"archived"`
	}
	OpenPlaceholder struct {
		MemberID    uuid.UUID `json:"member_id"`
		DisplayName string    `json:"display_name"`
	}
	JoinRequest struct {
		ID                uuid.UUID  `json:"id"`
		TripID            uuid.UUID  `json:"trip_id"`
		UserID            uuid.UUID  `json:"user_id"`
		RequesterName     string     `json:"requester_name"`
		ClaimMemberID     *uuid.UUID `json:"claim_member_id"`
		PlaceholderName   *string    `json:"placeholder_name"`
		DisplayName       *string    `json:"display_name"`
		Status            string     `json:"status"`
		RejectReason      *string    `json:"reject_reason"`
		ApprovedRole      *string    `json:"approved_role"`
		DecidedByMemberID *uuid.UUID `json:"decided_by_member_id"`
		CreatedAt         time.Time  `json:"created_at"`
		DecidedAt         *time.Time `json:"decided_at"`
	}
	JoinRequestList struct {
		Items []JoinRequest `json:"items"`
	}
)

// Path-only inputs.
type (
	TripRef        struct{ TripID uuid.UUID }
	MemberRef      struct{ TripID, MemberID uuid.UUID }
	JoinTokenRef   struct{ Token string }
	JoinRequestRef struct{ RequestID uuid.UUID }
)

// Opt tells "field absent" (Set = false) from "field: null" (Set, Val = nil) in a PATCH body.
type Opt[T any] struct {
	Set bool
	Val *T
}

func (o *Opt[T]) UnmarshalJSON(b []byte) error {
	o.Set = true
	if string(b) == "null" {
		o.Val = nil
		return nil
	}
	o.Val = new(T)
	return json.Unmarshal(b, o.Val)
}

// Inputs: openapi request body / query of the same operation.
type (
	ListTripsInput struct { // ?group&archived&favorite&cursor&limit
		Group    string
		Archived bool
		Favorite bool
		Cursor   string
		Limit    int
	}
	CreateTripInput struct { // TripCreate
		ID              uuid.UUID `json:"id"`
		Title           string    `json:"title"`
		Description     string    `json:"description"`
		Icon            string    `json:"icon"`
		BaseCurrency    string    `json:"base_currency"`
		Color           string    `json:"color"`
		StartDate       *string   `json:"start_date"`
		EndDate         *string   `json:"end_date"`
		DestinationName *string   `json:"destination_name"`
		Timezone        string    `json:"timezone"`
		Placeholders    []string  `json:"placeholders"`
	}
	UpdateTripInput struct { // TripUpdate
		TripID          uuid.UUID   `json:"-"`
		Version         int         `json:"version"`
		Title           Opt[string] `json:"title"`
		Description     Opt[string] `json:"description"`
		Icon            Opt[string] `json:"icon"`
		Color           Opt[string] `json:"color"`
		StartDate       Opt[string] `json:"start_date"`
		EndDate         Opt[string] `json:"end_date"`
		DestinationName Opt[string] `json:"destination_name"`
		BaseCurrency    Opt[string] `json:"base_currency"`
	}
	UpdateFxRatesInput struct { // TripFxRatesUpdate
		TripID uuid.UUID `json:"-"`
		Items  []struct {
			Currency   string `json:"currency"`
			RateToBase string `json:"rate_to_base"`
		} `json:"items"`
	}
	AddPlaceholderInput struct { // PlaceholderCreate
		TripID      uuid.UUID `json:"-"`
		ID          uuid.UUID `json:"id"`
		DisplayName string    `json:"display_name"`
	}
	UpdateMemberInput struct { // MemberUpdate
		TripID   uuid.UUID   `json:"-"`
		MemberID uuid.UUID   `json:"-"`
		Version  int         `json:"version"`
		Nickname Opt[string] `json:"nickname"`
	}
	TransferOwnerInput struct {
		TripID   uuid.UUID `json:"-"`
		MemberID uuid.UUID `json:"member_id"`
	}
	MergePlaceholderInput struct { // PlaceholderMerge
		TripID, MemberID uuid.UUID `json:"-"`
		UserMemberID     uuid.UUID `json:"user_member_id"`
	}
	CreateJoinRequestInput struct { // JoinRequestCreate
		Token         string     `json:"-"`
		ClaimMemberID *uuid.UUID `json:"claim_member_id"`
		DisplayName   *string    `json:"display_name"`
	}
	SetChatInput struct { // TripChatUpdate
		TripID  uuid.UUID `json:"-"`
		Enabled bool      `json:"enabled"`
	}
	ListJoinRequestsInput struct { // ?status
		TripID uuid.UUID
		Status string
	}
)

// ── Permission matrix (Domain Requirements §2.2, §2.3) ──

// lock says which trip states reject an action with 409 TRIP_LOCKED.
type lock int

const (
	lockNone         lock = iota
	lockArchived          // archived trips are read-only (FR-MEM-18)
	lockReadOnly          // archived or settled (FR-TRIP-11, §2.2 table)
	lockExpenses          // archived, settling or settled (§2.2 table)
	lockUnassignable      // archived or settled (FR-MEM-12)
)

type rule struct {
	ownerOnly bool
	lock      lock
}

// actions is the assertCan matrix. Other domains pass these names to AssertCan.
var actions = map[string]rule{
	"trip.view":                      {false, lockNone},
	"trip.favorite":                  {false, lockNone},
	"trip.edit":                      {true, lockReadOnly},
	"trip.transition":                {true, lockArchived},
	"trip.archive":                   {true, lockNone},
	"trip.delete":                    {true, lockNone},
	"trip.transfer_owner":            {true, lockArchived},
	"member.invite":                  {false, lockArchived},
	"member.edit_self":               {false, lockArchived},
	"member.add_placeholder":         {true, lockArchived},
	"member.remove":                  {true, lockArchived},
	"member.leave":                   {false, lockNone},
	"member.unassign":                {true, lockUnassignable},
	"member.merge":                   {true, lockArchived},
	"join_request.list":              {true, lockNone},
	"join_request.approve":           {true, lockArchived},
	"itinerary.edit":                 {true, lockReadOnly},
	"wishlist.edit_own":              {false, lockReadOnly},
	"wishlist.vote":                  {false, lockReadOnly},
	"expense.create":                 {false, lockExpenses},
	"settlement.mark_paid":           {false, lockArchived},
	"settlement.act_for_placeholder": {true, lockArchived},
	"chat.toggle":                    {true, lockArchived},
	"prep.edit":                      {false, lockArchived}, // Chuẩn bị (SCR-036): editable after the trip ends, not when archived
	"chat.read":                      {false, lockArchived}, // + chat_enabled, checked by chat
	"chat.send":                      {false, lockArchived}, // + chat_enabled, checked by chat
}

var (
	errNotFound  = apperr.New(apperr.NotFound, "trip not found")
	errForbidden = apperr.New(apperr.ForbiddenRole, "not allowed in this trip")
	errLocked    = apperr.New(apperr.TripLocked, "trip is read-only in its current state")
)

// Access is what AssertCan resolved: the caller's member and the trip state (other domains get it from
// AssertAccess when the role, status or dates decide more than the action matrix).
type Access struct {
	MemberID     uuid.UUID
	Role         string
	Status       string
	Archived     bool
	Version      int
	StartDate    *string
	EndDate      *string
	BaseCurrency string
	ChatEnabled  bool
}

// AssertCan is the shared permission + lock check every domain calls first inside its
// transaction (BACKEND §3); it returns the actor's member_id in the trip. The trip row is locked
// (FOR UPDATE) so the check holds until the caller commits. Unknown or deleted trip → 404;
// not an active member (incl. a pending requester, AC-TRIP-13) → 403; owner-only action → 403;
// state lock → 409 TRIP_LOCKED.
func (s *Service) AssertCan(ctx context.Context, tx pgx.Tx, actor auth.Actor, tripID uuid.UUID, action string) (uuid.UUID, error) {
	a, err := s.assertCan(ctx, tx, actor, tripID, action)
	return a.MemberID, err
}

// AssertAccess is AssertCan returning the whole Access.
func (s *Service) AssertAccess(ctx context.Context, tx pgx.Tx, actor auth.Actor, tripID uuid.UUID, action string) (Access, error) {
	return s.assertCan(ctx, tx, actor, tripID, action)
}

func (s *Service) assertCan(ctx context.Context, tx pgx.Tx, actor auth.Actor, tripID uuid.UUID, action string) (Access, error) {
	r, ok := actions[action]
	if !ok {
		return Access{}, errors.New("trip.AssertCan: unknown action " + action)
	}
	var a Access
	var mid *uuid.UUID
	var role *string
	err := tx.QueryRow(ctx, `
		SELECT t.status, t.archived_at IS NOT NULL, t.version, t.start_date::text, t.end_date::text, t.base_currency, t.chat_enabled, m.id, m.role
		FROM trip.trips t
		LEFT JOIN trip.trip_members m ON m.trip_id = t.id AND m.user_id = $2 AND m.left_at IS NULL
		WHERE t.id = $1 AND t.deleted_at IS NULL
		FOR UPDATE OF t`, tripID, actor.UserID).Scan(&a.Status, &a.Archived, &a.Version, &a.StartDate, &a.EndDate, &a.BaseCurrency, &a.ChatEnabled, &mid, &role)
	if errors.Is(err, pgx.ErrNoRows) {
		return Access{}, errNotFound
	}
	if err != nil {
		return Access{}, err
	}
	if mid == nil || (r.ownerOnly && *role != "owner") {
		return Access{}, errForbidden
	}
	a.MemberID, a.Role = *mid, *role
	if locked(r.lock, a.Status, a.Archived) {
		return Access{}, errLocked
	}
	return a, nil
}

func locked(l lock, status string, archived bool) bool {
	switch l {
	case lockArchived:
		return archived
	case lockReadOnly, lockUnassignable:
		return archived || status == "settled"
	case lockExpenses:
		return archived || status == "settling" || status == "settled"
	}
	return false
}

// read runs fn in a transaction: reads reuse the tx-based helpers (READ COMMITTED, cheap).
func (s *Service) read(ctx context.Context, fn func(pgx.Tx) error) error {
	return db.WithTx(ctx, s.pool, fn)
}
