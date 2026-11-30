// Package user is the User domain (Domain Requirements §1): sign-in, sessions, profile,
// account deletion and personal data export.
//
// Real: guest / Google sign-in, refresh rotation with reuse detection, upgrade (without
// transfer_guest_data), logout, GET /me (BACKEND §7, §12.1). The rest returns NOT_IMPLEMENTED.
// Queries are inline pgx until sqlc lands (BACKEND §1).
package user

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/db"
)

// RefreshTTL is the refresh token lifetime; each rotation starts a new 30 days (FR-USER-02).
const RefreshTTL = 30 * 24 * time.Hour

const (
	googleIssuer = "https://accounts.google.com" // go-oidc also accepts "accounts.google.com"
	googleCerts  = "https://www.googleapis.com/oauth2/v3/certs"
)

type Service struct {
	pool       *pgxpool.Pool
	tokens     *auth.Tokens
	google     *oidc.IDTokenVerifier
	googleAuds []string // GOOGLE_CLIENT_IDS: Android, iOS, web of this environment

	// MergeTrips is Trip's synchronous handler of user.user.merged {from_user_id, to_user_id} (FR-USER-14),
	// run in the upgrade transaction. Set by cmd/server to trip.Service.MergeUser: a func, not an import,
	// because Trip depends on User and never the reverse (BACKEND §2.2). Stands in for platform/events.
	MergeTrips func(ctx context.Context, tx pgx.Tx, from, to uuid.UUID, guestName string) error
}

func NewService(pool *pgxpool.Pool, tokens *auth.Tokens, googleClientIDs []string) *Service {
	// Keys are fetched lazily on the first Google sign-in and cached, so startup needs no network.
	keys := oidc.NewRemoteKeySet(context.Background(), googleCerts)
	return &Service{
		pool:       pool,
		tokens:     tokens,
		google:     oidc.NewVerifier(googleIssuer, keys, &oidc.Config{SkipClientIDCheck: true}), // aud checked against all our client IDs below
		googleAuds: googleClientIDs,
	}
}

// Response types (openapi schemas).
type (
	AuthSession struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		User         User   `json:"user"`
	}
	User struct {
		ID              uuid.UUID `json:"id"`
		Email           *string   `json:"email"`
		IsGuest         bool      `json:"is_guest"`
		DisplayName     string    `json:"display_name"`
		Locale          string    `json:"locale"`
		DefaultCurrency string    `json:"default_currency"`
		Version         int       `json:"version"`
	}
	ExportStatus struct{}
)

// Inputs: openapi request body of the same operation.
type (
	AuthGuestInput struct { // GuestAuthRequest
		DeviceID    string `json:"device_id"`
		DisplayName string `json:"display_name"`
		Locale      string `json:"locale"`
	}
	AuthOAuthInput struct { // OAuthRequest + path provider
		Provider    string `json:"-"`
		IDToken     string `json:"id_token"`
		DeviceID    string `json:"device_id"`
		DisplayName string `json:"display_name"`
		Locale      string `json:"locale"`
	}
	AuthUpgradeInput struct { // UpgradeRequest
		Provider          string `json:"provider"`
		IDToken           string `json:"id_token"`
		TransferGuestData bool   `json:"transfer_guest_data"`
	}
	AuthRefreshInput struct { // RefreshRequest
		RefreshToken string `json:"refresh_token"`
	}
	LogoutInput struct { // LogoutRequest
		AllDevices bool `json:"all_devices"`
	}
	UpdateMeInput struct{} // UserUpdate
	DeleteMeInput struct{} // DeleteMeRequest
)

var (
	errSession     = apperr.New(apperr.Unauthenticated, "session expired, sign in again")
	errGoogleToken = apperr.New(apperr.Unauthenticated, "invalid Google id_token")
)

// AuthGuest, AuthOAuth and AuthRefresh are public: there is no actor yet.

// AuthGuest creates a guest user bound to device_id, or signs that device's guest in again
// (FR-USER-11). A device_id whose guest was upgraded has no device identity any more (AuthUpgrade),
// so it gets a fresh guest instead of the Google account.
func (s *Service) AuthGuest(ctx context.Context, in AuthGuestInput) (AuthSession, error) {
	f := map[string]string{}
	checkDevice(in.DeviceID, f)
	name := checkName(in.DisplayName, true, f)
	locale := checkLocale(in.Locale, f)
	if len(f) > 0 {
		return AuthSession{}, apperr.Validation(f)
	}

	var out AuthSession
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		u, err := userByIdentity(ctx, tx, "device", in.DeviceID)
		if errors.Is(err, pgx.ErrNoRows) {
			u, err = createUser(ctx, tx, "device", in.DeviceID, nil, true, name, locale)
		}
		if err != nil {
			return err
		}
		out, err = s.newSession(ctx, tx, u, in.DeviceID, uuid.Nil)
		return err
	})
	return out, err
}

// AuthOAuth signs in with a Google id_token; first sign-in creates the user (FR-USER-01, FR-USER-03).
func (s *Service) AuthOAuth(ctx context.Context, in AuthOAuthInput) (AuthSession, error) {
	f := map[string]string{}
	if in.Provider != "google" {
		f["provider"] = "must be google"
	}
	checkDevice(in.DeviceID, f)
	name := checkName(in.DisplayName, false, f)
	locale := checkLocale(in.Locale, f)
	if in.IDToken == "" {
		f["id_token"] = "required"
	}
	if len(f) > 0 {
		return AuthSession{}, apperr.Validation(f)
	}
	g, err := s.verifyGoogle(ctx, in.IDToken)
	if err != nil {
		return AuthSession{}, err
	}

	var out AuthSession
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		u, err := userByIdentity(ctx, tx, "google", g.sub)
		if errors.Is(err, pgx.ErrNoRows) {
			u, err = createUser(ctx, tx, "google", g.sub, g.email, false, firstName(name, g), locale)
		}
		if err != nil {
			return err
		}
		out, err = s.newSession(ctx, tx, u, in.DeviceID, uuid.Nil)
		return err
	})
	return out, err
}

// AuthRefresh rotates the refresh token. Presenting a token that was already rotated or revoked
// revokes its whole family and fails (FR-USER-02, AC-USER-01): either the client or a thief
// holds a stale copy, and we cannot tell which.
func (s *Service) AuthRefresh(ctx context.Context, in AuthRefreshInput) (AuthSession, error) {
	if in.RefreshToken == "" {
		return AuthSession{}, errSession
	}
	hash := sha256.Sum256([]byte(in.RefreshToken))

	var out AuthSession
	var reused bool
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var sid, uid, family uuid.UUID
		var device string
		var expires time.Time
		var revoked *time.Time
		err := tx.QueryRow(ctx, `
			SELECT id, user_id, family_id, device_id, expires_at, revoked_at
			FROM "user".sessions WHERE refresh_token_hash = $1 FOR UPDATE`, hash[:]).
			Scan(&sid, &uid, &family, &device, &expires, &revoked)
		if errors.Is(err, pgx.ErrNoRows) {
			return errSession
		}
		if err != nil {
			return err
		}
		if revoked != nil {
			// Commit the family revocation, then fail below (an error here would roll it back).
			reused = true
			_, err := tx.Exec(ctx, `UPDATE "user".sessions SET revoked_at = now() WHERE family_id = $1 AND revoked_at IS NULL`, family)
			return err
		}
		if time.Now().After(expires) {
			return errSession
		}
		if _, err := tx.Exec(ctx, `UPDATE "user".sessions SET revoked_at = now(), last_used_at = now() WHERE id = $1`, sid); err != nil {
			return err
		}
		u, err := scanUser(tx.QueryRow(ctx, `
			UPDATE "user".users u SET last_active_at = now()
			WHERE u.id = $1 AND u.deleted_at IS NULL RETURNING `+userCols, uid))
		if errors.Is(err, pgx.ErrNoRows) {
			return errSession
		}
		if err != nil {
			return err
		}
		out, err = s.newSession(ctx, tx, u, device, family)
		return err
	})
	if reused {
		slog.WarnContext(ctx, "refresh token reuse, session family revoked")
		return AuthSession{}, errSession
	}
	return out, err
}

// AuthUpgrade attaches a Google identity to the guest's own user_id (FR-USER-13). If that
// identity already belongs to another account → 409 IDENTITY_IN_USE (FR-USER-14).
func (s *Service) AuthUpgrade(ctx context.Context, actor auth.Actor, in AuthUpgradeInput) (AuthSession, error) {
	f := map[string]string{}
	if in.Provider != "google" {
		f["provider"] = "must be google"
	}
	if in.IDToken == "" {
		f["id_token"] = "required"
	}
	if len(f) > 0 {
		return AuthSession{}, apperr.Validation(f)
	}
	g, err := s.verifyGoogle(ctx, in.IDToken)
	if err != nil {
		return AuthSession{}, err
	}

	var out AuthSession
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		me, err := scanUser(tx.QueryRow(ctx, `SELECT `+userCols+` FROM "user".users u WHERE u.id = $1 AND u.deleted_at IS NULL FOR UPDATE`, actor.UserID))
		if errors.Is(err, pgx.ErrNoRows) {
			return errSession
		}
		if err != nil {
			return err
		}
		if !me.IsGuest {
			return apperr.Validation(map[string]string{"provider": "account is already signed in with Google"})
		}

		owner, err := userByIdentity(ctx, tx, "google", g.sub)
		switch {
		case err == nil && !in.TransferGuestData:
			return &apperr.Error{Code: apperr.IdentityInUse, Message: "this Google account already has TripBunch data",
				Details: map[string]any{"provider": "google", "display_name": owner.DisplayName, "email": owner.Email}}
		case err == nil:
			out, err = s.transferGuest(ctx, tx, actor, me, owner)
			return err
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}

		var device string
		var family uuid.UUID
		err = tx.QueryRow(ctx, `
			UPDATE "user".sessions SET revoked_at = now()
			WHERE id = $1 AND revoked_at IS NULL RETURNING device_id, family_id`, actor.SessionID).Scan(&device, &family)
		if errors.Is(err, pgx.ErrNoRows) {
			return errSession
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO "user".auth_identities (provider, provider_subject, user_id) VALUES ('google', $1, $2)`, g.sub, me.ID); err != nil {
			return err
		}
		// The device_id alone must no longer open an account that now has Google sign-in.
		if _, err := tx.Exec(ctx, `DELETE FROM "user".auth_identities WHERE provider = 'device' AND user_id = $1`, me.ID); err != nil {
			return err
		}
		u, err := scanUser(tx.QueryRow(ctx, `
			UPDATE "user".users u SET is_guest = false, email = $2, updated_at = now(), version = version + 1
			WHERE u.id = $1 RETURNING `+userCols, me.ID, g.email))
		if err != nil {
			return err
		}
		// TODO(worker): publish user.user.upgraded through the River outbox in this tx (BACKEND §5).
		out, err = s.newSession(ctx, tx, u, device, family)
		return err
	})
	return out, err
}

// transferGuest moves the guest's trips to owner, the account that already holds the Google identity,
// then deletes the guest and signs in as owner (FR-USER-14, SEQUENCE_DIAGRAMS §9). One transaction:
// any error rolls everything back and the guest session stays.
func (s *Service) transferGuest(ctx context.Context, tx pgx.Tx, actor auth.Actor, guest, owner User) (AuthSession, error) {
	var device string
	err := tx.QueryRow(ctx, `SELECT device_id FROM "user".sessions WHERE id = $1 AND revoked_at IS NULL`, actor.SessionID).Scan(&device)
	if errors.Is(err, pgx.ErrNoRows) {
		return AuthSession{}, errSession
	}
	if err != nil {
		return AuthSession{}, err
	}
	if err := s.MergeTrips(ctx, tx, guest.ID, owner.ID, guest.DisplayName); err != nil {
		return AuthSession{}, err
	}
	for _, q := range []string{
		`UPDATE "user".sessions SET revoked_at = now() WHERE user_id = $1 AND revoked_at IS NULL`,
		`DELETE FROM "user".auth_identities WHERE user_id = $1`, // the device_id must not reopen the deleted guest
		`UPDATE "user".users SET deleted_at = now(), updated_at = now(), version = version + 1 WHERE id = $1`,
	} {
		if _, err := tx.Exec(ctx, q, guest.ID); err != nil {
			return AuthSession{}, err
		}
	}
	// No user.user.deleted: the guest is no member anywhere now (BACKEND §12.1).
	// TODO(worker): publish user.user.merged {from_user_id, to_user_id} through the River outbox for History (BACKEND §5).
	return s.newSession(ctx, tx, owner, device, uuid.Nil)
}

// DisplayNames returns the account names of ids for Trip (member names, FR-MEM-04 checks). Deleted
// accounts read "Người dùng đã xoá", deleted guests "Khách đã rời" (FR-USER-09, FR-USER-15).
func (s *Service) DisplayNames(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	rows, _ := tx.Query(ctx, `
		SELECT id, CASE WHEN deleted_at IS NULL THEN display_name WHEN is_guest THEN 'Khách đã rời' ELSE 'Người dùng đã xoá' END
		FROM "user".users WHERE id = ANY($1)`, ids)
	out := map[uuid.UUID]string{}
	var id uuid.UUID
	var name string
	_, err := pgx.ForEachRow(rows, []any{&id, &name}, func() error { out[id] = name; return nil })
	return out, err
}

// Logout revokes this session, or every session of the user. Access tokens already issued stay
// valid until they expire (≤ 1h, httpx.Auth does not hit the DB).
func (s *Service) Logout(ctx context.Context, actor auth.Actor, in LogoutInput) error {
	var err error
	if in.AllDevices {
		_, err = s.pool.Exec(ctx, `UPDATE "user".sessions SET revoked_at = now() WHERE user_id = $1 AND revoked_at IS NULL`, actor.UserID)
	} else {
		_, err = s.pool.Exec(ctx, `UPDATE "user".sessions SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL`, actor.SessionID)
	}
	return err
}

func (s *Service) GetMe(ctx context.Context, actor auth.Actor) (User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx, `SELECT `+userCols+` FROM "user".users u WHERE u.id = $1 AND u.deleted_at IS NULL`, actor.UserID))
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, errSession
	}
	return u, err
}

func (s *Service) UpdateMe(ctx context.Context, actor auth.Actor, in UpdateMeInput) (User, error) {
	return User{}, apperr.NotImplementedYet("user.UpdateMe")
}

func (s *Service) DeleteMe(ctx context.Context, actor auth.Actor, in DeleteMeInput) error {
	// When implemented: also delete the user's auth_identities, or the Google sub can never sign up again.
	return apperr.NotImplementedYet("user.DeleteMe")
}

func (s *Service) RequestExport(ctx context.Context, actor auth.Actor) error {
	return apperr.NotImplementedYet("user.RequestExport")
}

func (s *Service) GetExport(ctx context.Context, actor auth.Actor) (ExportStatus, error) {
	return ExportStatus{}, apperr.NotImplementedYet("user.GetExport")
}

// ── helpers ──

// userCols needs the users table aliased as u.
const userCols = `u.id, u.email::text, u.is_guest, u.display_name, u.locale, u.default_currency, u.version`

func scanUser(row pgx.Row) (User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Email, &u.IsGuest, &u.DisplayName, &u.Locale, &u.DefaultCurrency, &u.Version)
	return u, err
}

func userByIdentity(ctx context.Context, tx pgx.Tx, provider, subject string) (User, error) {
	return scanUser(tx.QueryRow(ctx, `
		SELECT `+userCols+` FROM "user".auth_identities i JOIN "user".users u ON u.id = i.user_id
		WHERE i.provider = $1 AND i.provider_subject = $2 AND u.deleted_at IS NULL`, provider, subject))
}

// defaultCurrency by locale (FR-USER-04).
var defaultCurrency = map[string]string{"vi": "VND", "en": "USD"}

func createUser(ctx context.Context, tx pgx.Tx, provider, subject string, email *string, guest bool, name, locale string) (User, error) {
	u, err := scanUser(tx.QueryRow(ctx, `
		INSERT INTO "user".users AS u (id, email, is_guest, display_name, locale, default_currency)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING `+userCols,
		uuid.Must(uuid.NewV7()), email, guest, name, locale, defaultCurrency[locale]))
	if err != nil {
		return User{}, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO "user".auth_identities (provider, provider_subject, user_id) VALUES ($1, $2, $3)`, provider, subject, u.ID)
	return u, err
}

// newSession stores a new refresh token (only its SHA-256) and signs the access token.
// family = uuid.Nil starts a new family (new sign-in); rotation and upgrade keep the family.
func (s *Service) newSession(ctx context.Context, tx pgx.Tx, u User, device string, family uuid.UUID) (AuthSession, error) {
	raw := make([]byte, 32) // 256-bit (BACKEND §7)
	rand.Read(raw)
	refresh := base64.RawURLEncoding.EncodeToString(raw)
	hash := sha256.Sum256([]byte(refresh))
	sid := uuid.Must(uuid.NewV7())
	if family == uuid.Nil {
		family = sid
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO "user".sessions (id, user_id, device_id, refresh_token_hash, family_id, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)`, sid, u.ID, device, hash[:], family, time.Now().Add(RefreshTTL)); err != nil {
		return AuthSession{}, err
	}
	access, err := s.tokens.Issue(auth.Actor{UserID: u.ID, SessionID: sid})
	if err != nil {
		return AuthSession{}, err
	}
	return AuthSession{AccessToken: access, RefreshToken: refresh, ExpiresIn: int(auth.AccessTTL.Seconds()), User: u}, nil
}

type googleID struct {
	sub   string
	email *string // only when Google says it is verified
	name  string
}

// verifyGoogle checks signature (JWKS), iss, exp, and that aud is one of this environment's client IDs.
func (s *Service) verifyGoogle(ctx context.Context, raw string) (googleID, error) {
	t, err := s.google.Verify(ctx, raw)
	if err != nil {
		slog.DebugContext(ctx, "google id_token rejected", "err", err)
		return googleID{}, errGoogleToken
	}
	if !slices.ContainsFunc(t.Audience, func(a string) bool { return slices.Contains(s.googleAuds, a) }) {
		// Usual cause: the app build uses an OAuth client ID missing from GOOGLE_CLIENT_IDS.
		slog.WarnContext(ctx, "google id_token audience not allowed", "aud", t.Audience)
		return googleID{}, errGoogleToken
	}
	var c struct {
		Email    string `json:"email"`
		Verified bool   `json:"email_verified"`
		Name     string `json:"name"`
	}
	if err := t.Claims(&c); err != nil {
		return googleID{}, errGoogleToken
	}
	g := googleID{sub: t.Subject, name: c.Name}
	if c.Verified && c.Email != "" {
		g.email = &c.Email
	}
	return g, nil
}

func checkDevice(id string, f map[string]string) {
	if n := len(id); n < 8 || n > 128 {
		f["device_id"] = "must be 8-128 characters"
	}
}

// checkName trims and checks 1–50 characters (FR-USER-04); empty is allowed when !required.
func checkName(name string, required bool, f map[string]string) string {
	name = strings.TrimSpace(name)
	if n := utf8.RuneCountInString(name); n > 50 || (required && n == 0) {
		f["display_name"] = "must be 1-50 characters"
	}
	return name
}

func checkLocale(l string, f map[string]string) string {
	if l == "" {
		return "vi"
	}
	if _, ok := defaultCurrency[l]; !ok {
		f["locale"] = "must be vi or en"
	}
	return l
}

// firstName picks the display name of a new Google user: what the app sent, else Google's name,
// else the email's local part, cut to 50 characters.
func firstName(sent string, g googleID) string {
	name := sent
	if name == "" {
		name = strings.TrimSpace(g.name)
	}
	if name == "" && g.email != nil {
		name, _, _ = strings.Cut(*g.email, "@")
	}
	if name == "" {
		name = "TripBunch"
	}
	if r := []rune(name); len(r) > 50 {
		name = strings.TrimSpace(string(r[:50]))
	}
	return name
}
