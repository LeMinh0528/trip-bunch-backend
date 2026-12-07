package trip

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/user"
)

// Service-level tests on a real Postgres (TEST_DATABASE_URL, see remove_test.go). Service methods run their
// own transactions, so each test deletes what it created in t.Cleanup.

func testService(t *testing.T) (*Service, *pgxpool.Pool) {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	s := NewService(pool)
	s.Users = user.NewService(pool, nil, nil)
	s.PublicBaseURL = "https://tripbunchapp.com"
	return s, pool
}

func testUser(t *testing.T, pool *pgxpool.Pool, name string) auth.Actor {
	t.Helper()
	id := uuid.Must(uuid.NewV7())
	if _, err := pool.Exec(context.Background(), `INSERT INTO "user".users (id, display_name) VALUES ($1, $2)`, id, name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Exec(context.Background(), `DELETE FROM "user".users WHERE id = $1`, id) })
	return auth.Actor{UserID: id, SessionID: uuid.Must(uuid.NewV7())}
}

func cleanupTrip(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) {
	t.Cleanup(func() {
		ctx := context.Background()
		for _, q := range []string{
			`DELETE FROM platform.change_log WHERE trip_id = $1`,
			`DELETE FROM trip.join_requests WHERE trip_id = $1`,
			`DELETE FROM trip.trip_join_links WHERE trip_id = $1`,
			`DELETE FROM trip.trip_fx_rates WHERE trip_id = $1`,
			`DELETE FROM trip.trip_status_history WHERE trip_id = $1`,
			`DELETE FROM trip.trip_members WHERE trip_id = $1`,
			`DELETE FROM trip.trips WHERE id = $1`,
		} {
			if _, err := pool.Exec(ctx, q, id); err != nil {
				t.Errorf("cleanup %s: %v", q, err)
			}
		}
	})
}

func code(err error) apperr.Code {
	if e, ok := apperr.As(err); ok {
		return e.Code
	}
	if err != nil {
		return "OTHER: " + apperr.Code(err.Error())
	}
	return ""
}

func newTripInput(placeholders ...string) CreateTripInput {
	return CreateTripInput{ID: uuid.Must(uuid.NewV7()), Title: "Đà Lạt", Description: "Hẹn 7h", Icon: "plane",
		Color: "blue", BaseCurrency: "VND", Timezone: "Asia/Ho_Chi_Minh", Placeholders: placeholders}
}

func TestCreateTrip(t *testing.T) {
	s, pool := testService(t)
	ctx := context.Background()
	owner := testUser(t, pool, "Minh")

	in := newTripInput("Lan", "Huy")
	cleanupTrip(t, pool, in.ID)
	out, created, err := s.CreateTrip(ctx, owner, in)
	if err != nil || !created {
		t.Fatalf("create: %v created=%v", err, created)
	}
	if len(out.Members) != 3 || out.Trip.Me.Role != "owner" || out.Trip.Status != "planning" || out.Trip.MemberCount != 3 {
		t.Fatalf("created trip = %+v, members %d", out.Trip, len(out.Members))
	}
	if len(out.JoinLink.URL) != len("https://tripbunchapp.com/i/")+22 {
		t.Errorf("join link = %q", out.JoinLink.URL)
	}

	// Replay: same id + content → same trip, not created again (FR-SYNC-20).
	again, created, err := s.CreateTrip(ctx, owner, newTripInputWithID(in))
	if err != nil || created || again.Trip.ID != in.ID || again.JoinLink != out.JoinLink {
		t.Fatalf("replay: %v created=%v", err, created)
	}
	// Same id, other content → 409.
	other := newTripInputWithID(in)
	other.Title = "Huế"
	if _, _, err := s.CreateTrip(ctx, owner, other); code(err) != apperr.VersionConflict {
		t.Errorf("same id, other content: %v, want VERSION_CONFLICT", err)
	}

	// FR-MEM-04 (AC-TRIP-20): placeholders differing only by case, or equal to the Owner's name → 422.
	for _, names := range [][]string{{"Lan", "lan"}, {" minh "}} {
		bad := newTripInput(names...)
		cleanupTrip(t, pool, bad.ID)
		if _, _, err := s.CreateTrip(ctx, owner, bad); code(err) != apperr.ValidationFailed {
			t.Errorf("placeholders %q: %v, want VALIDATION_FAILED", names, err)
		}
	}

	page, err := s.ListTrips(ctx, owner, ListTripsInput{Group: "upcoming"})
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != in.ID || len(page.Items[0].MemberPreview) != 3 {
		t.Errorf("list upcoming: %v %+v", err, page)
	}
}

func newTripInputWithID(in CreateTripInput) CreateTripInput {
	out := newTripInput(in.Placeholders...)
	out.ID = in.ID
	return out
}

func TestAssertCanAndJoin(t *testing.T) {
	s, pool := testService(t)
	ctx := context.Background()
	owner := testUser(t, pool, "Minh")
	lan := testUser(t, pool, "Lan thật")
	huy := testUser(t, pool, "Huy")
	stranger := testUser(t, pool, "Khách lạ")

	in := newTripInput("Lan")
	cleanupTrip(t, pool, in.ID)
	created, _, err := s.CreateTrip(ctx, owner, in)
	if err != nil {
		t.Fatal(err)
	}
	token := created.JoinLink.URL[len(created.JoinLink.URL)-22:]
	var placeholder uuid.UUID
	for _, m := range created.Members {
		if m.IsPlaceholder {
			placeholder = m.ID
		}
	}

	// Not a member (incl. a pending requester) → 403 (AC-TRIP-13).
	if _, err := s.GetTrip(ctx, stranger, TripRef{in.ID}); code(err) != apperr.ForbiddenRole {
		t.Errorf("stranger view: %v", err)
	}

	// Lan and Huy both ask for placeholder "Lan"; approving Lan rejects Huy (AC-TRIP-15).
	preview, err := s.PreviewJoin(ctx, lan, JoinTokenRef{token})
	if err != nil || len(preview.OpenPlaceholders) != 1 || preview.OwnerName != "Minh" || preview.IsMember {
		t.Fatalf("preview: %v %+v", err, preview)
	}
	reqLan, err := s.CreateJoinRequest(ctx, lan, CreateJoinRequestInput{Token: token, ClaimMemberID: &placeholder})
	if err != nil {
		t.Fatal(err)
	}
	reqHuy, err := s.CreateJoinRequest(ctx, huy, CreateJoinRequestInput{Token: token, ClaimMemberID: &placeholder})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateJoinRequest(ctx, huy, CreateJoinRequestInput{Token: token, DisplayName: ptr("Huy")}); code(err) != apperr.InvalidTransition {
		t.Errorf("second pending request: %v, want INVALID_TRANSITION", err)
	}
	// Participant-only actions: Huy is not a member yet → 403 on approve (AC-TRIP-14 covered below for a participant).
	m, err := s.ApproveJoinRequest(ctx, owner, JoinRequestRef{reqLan.ID})
	if err != nil || m.ID != placeholder || m.UserID == nil || *m.UserID != lan.UserID || m.ClaimedAt == nil {
		t.Fatalf("approve claim: %v %+v", err, m)
	}
	reqs, err := s.ListJoinRequests(ctx, owner, ListJoinRequestsInput{TripID: in.ID})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range reqs.Items {
		if r.ID == reqHuy.ID && (r.Status != "rejected" || r.RejectReason == nil || *r.RejectReason != "placeholder_taken") {
			t.Errorf("Huy's request = %s %v, want rejected placeholder_taken", r.Status, r.RejectReason)
		}
	}

	// Lan is a Participant now: owner-only actions → 403 (AC-TRIP-10, AC-TRIP-14, AC-TRIP-18).
	if _, err := s.ArchiveTrip(ctx, lan, TripRef{in.ID}); code(err) != apperr.ForbiddenRole {
		t.Errorf("participant archive: %v", err)
	}
	if _, _, err := s.AddPlaceholder(ctx, lan, AddPlaceholderInput{TripID: in.ID, ID: uuid.Must(uuid.NewV7()), DisplayName: "Tú"}); code(err) != apperr.ForbiddenRole {
		t.Errorf("participant add placeholder: %v", err)
	}

	// Huy asks again with a new name; the name rule is checked (FR-MEM-15).
	if _, err := s.CreateJoinRequest(ctx, huy, CreateJoinRequestInput{Token: token, DisplayName: ptr("LAN")}); code(err) != apperr.ValidationFailed {
		t.Errorf("new name equal to a member's: %v, want VALIDATION_FAILED", err)
	}
	reqHuy2, err := s.CreateJoinRequest(ctx, huy, CreateJoinRequestInput{Token: token, DisplayName: ptr("Huy")})
	if err != nil {
		t.Fatal(err)
	}
	if m, err := s.ApproveJoinRequest(ctx, owner, JoinRequestRef{reqHuy2.ID}); err != nil || m.DisplayName != "Huy" || m.Role != "participant" {
		t.Errorf("approve new name: %v %+v", err, m)
	}

	// Archived → member writes and join requests are locked (AC-TRIP-17), reads still work.
	if _, err := s.ArchiveTrip(ctx, owner, TripRef{in.ID}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddPlaceholder(ctx, owner, AddPlaceholderInput{TripID: in.ID, ID: uuid.Must(uuid.NewV7()), DisplayName: "Tú"}); code(err) != apperr.TripLocked {
		t.Errorf("archived add placeholder: %v, want TRIP_LOCKED", err)
	}
	if _, err := s.CreateJoinRequest(ctx, stranger, CreateJoinRequestInput{Token: token, DisplayName: ptr("Tú")}); code(err) != apperr.TripLocked {
		t.Errorf("archived join request: %v, want TRIP_LOCKED", err)
	}
	if _, err := s.GetTrip(ctx, lan, TripRef{in.ID}); err != nil {
		t.Errorf("archived view: %v", err)
	}

	// Deleted → link invalid (AC-TRIP-03).
	if err := s.DeleteTrip(ctx, owner, TripRef{in.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PreviewJoin(ctx, stranger, JoinTokenRef{token}); code(err) != apperr.JoinLinkInvalid {
		t.Errorf("deleted trip preview: %v, want JOIN_LINK_INVALID", err)
	}
}

func TestUpdateTripAndMembers(t *testing.T) {
	s, pool := testService(t)
	ctx := context.Background()
	owner := testUser(t, pool, "Minh")

	in := newTripInput("Lan")
	cleanupTrip(t, pool, in.ID)
	created, _, err := s.CreateTrip(ctx, owner, in)
	if err != nil {
		t.Fatal(err)
	}
	title := "Đà Lạt 2"
	start, end := "2026-12-20", "2026-12-22"
	up, err := s.UpdateTrip(ctx, owner, UpdateTripInput{TripID: in.ID, Version: created.Trip.Version,
		Title: Opt[string]{Set: true, Val: &title}, StartDate: Opt[string]{Set: true, Val: &start}, EndDate: Opt[string]{Set: true, Val: &end}})
	if err != nil || up.Title != title || up.StartDate == nil || *up.StartDate != start || up.Version != 2 {
		t.Fatalf("update: %v %+v", err, up.Trip)
	}
	// Stale version → 409 with the current trip.
	if _, err := s.UpdateTrip(ctx, owner, UpdateTripInput{TripID: in.ID, Version: 1, Title: Opt[string]{Set: true, Val: &title}}); code(err) != apperr.VersionConflict {
		t.Errorf("stale update: %v", err)
	}
	// end without start → 422.
	if _, err := s.UpdateTrip(ctx, owner, UpdateTripInput{TripID: in.ID, Version: 2, StartDate: Opt[string]{Set: true}}); code(err) != apperr.ValidationFailed {
		t.Errorf("clear start keeping end: %v", err)
	}

	// Rename the placeholder onto the Owner's name → 422; to a free name → ok.
	var ph Member
	for _, m := range created.Members {
		if m.IsPlaceholder {
			ph = m
		}
	}
	if _, err := s.UpdateMember(ctx, owner, UpdateMemberInput{TripID: in.ID, MemberID: ph.ID, Version: ph.Version, Nickname: Opt[string]{Set: true, Val: ptr("MINH")}}); code(err) != apperr.ValidationFailed {
		t.Errorf("rename onto owner: %v", err)
	}
	if m, err := s.UpdateMember(ctx, owner, UpdateMemberInput{TripID: in.ID, MemberID: ph.ID, Version: ph.Version, Nickname: Opt[string]{Set: true, Val: ptr("Lan Anh")}}); err != nil || m.DisplayName != "Lan Anh" {
		t.Errorf("rename placeholder: %v %+v", err, m)
	}
	// Placeholder in no expense → removable (port says balance 0).
	s.MemberRemoval = nil
	if err := s.RemoveMember(ctx, owner, MemberRef{TripID: in.ID, MemberID: ph.ID}); err != nil {
		t.Errorf("remove placeholder: %v", err)
	}
	if trip, err := s.StartTrip(ctx, owner, TripRef{in.ID}); err != nil || trip.Status != "ongoing" {
		t.Errorf("start: %v %s", err, trip.Status)
	}
	if _, err := s.StartTrip(ctx, owner, TripRef{in.ID}); code(err) != apperr.InvalidTransition {
		t.Errorf("start twice: %v", err)
	}
	var changes int
	pool.QueryRow(ctx, `SELECT count(*) FROM platform.change_log WHERE trip_id = $1`, in.ID).Scan(&changes)
	if changes < 6 {
		t.Errorf("change_log rows = %d, want every write logged", changes)
	}
}
