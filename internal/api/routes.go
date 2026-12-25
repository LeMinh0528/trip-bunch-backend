package api

import (
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"tripbunch/backend/internal/chat"
	"tripbunch/backend/internal/expense"
	"tripbunch/backend/internal/history"
	"tripbunch/backend/internal/itinerary"
	"tripbunch/backend/internal/platform/apperr"
	"tripbunch/backend/internal/platform/auth"
	"tripbunch/backend/internal/platform/httpx"
	"tripbunch/backend/internal/prep"
	"tripbunch/backend/internal/settlement"
	"tripbunch/backend/internal/sync"
	"tripbunch/backend/internal/trip"
	"tripbunch/backend/internal/user"
)

type handlerFunc = func(http.ResponseWriter, *http.Request)

// registerV1 wires every path + method of api/openapi.yaml (servers: /v1).
// Stand-in until oapi-codegen strict-server replaces it (ADR-004): query parameters, request
// bodies and X-Client-At are not read yet except where a handler says so.
func registerV1(mux *http.ServeMux, s Services, tokens *auth.Tokens) {
	authed := httpx.Auth(tokens.Verify)
	public := func(pattern string, h handlerFunc) { mux.HandleFunc(pattern, h) }
	private := func(pattern string, h handlerFunc) { mux.Handle(pattern, authed(http.HandlerFunc(h))) }
	guests := newWindowLimit(5, time.Hour)      // 5 guest sign-ins / IP / hour (BACKEND §12.1)
	messages := newWindowLimit(30, time.Minute) // 30 chat messages / member / trip / minute (CHAT.md R11)

	// ── Auth ── (guest, oauth, refresh are security: [] in openapi)
	public("POST /v1/auth/guest", func(w http.ResponseWriter, r *http.Request) {
		if !guests.allow(clientIP(r)) {
			httpx.WriteError(w, r, apperr.New(apperr.RateLimited, "too many guest sign-ins, try again later"))
			return
		}
		var in user.AuthGuestInput
		if !decode(w, r, &in) {
			return
		}
		out, err := s.User.AuthGuest(r.Context(), in)
		reply(w, r, http.StatusOK, out, err)
	})
	public("POST /v1/auth/oauth/{provider}", func(w http.ResponseWriter, r *http.Request) {
		in := user.AuthOAuthInput{Provider: r.PathValue("provider")}
		if !decode(w, r, &in) {
			return
		}
		out, err := s.User.AuthOAuth(r.Context(), in)
		reply(w, r, http.StatusOK, out, err)
	})
	public("POST /v1/auth/refresh", func(w http.ResponseWriter, r *http.Request) {
		var in user.AuthRefreshInput
		if !decode(w, r, &in) {
			return
		}
		out, err := s.User.AuthRefresh(r.Context(), in)
		reply(w, r, http.StatusOK, out, err)
	})
	private("POST /v1/auth/upgrade", func(w http.ResponseWriter, r *http.Request) {
		var in user.AuthUpgradeInput
		if !decode(w, r, &in) {
			return
		}
		out, err := s.User.AuthUpgrade(r.Context(), actor(r), in)
		reply(w, r, http.StatusOK, out, err)
	})
	private("POST /v1/auth/logout", func(w http.ResponseWriter, r *http.Request) {
		var in user.LogoutInput // body is optional
		if r.ContentLength != 0 && !decode(w, r, &in) {
			return
		}
		err := s.User.Logout(r.Context(), actor(r), in)
		reply(w, r, http.StatusNoContent, nil, err)
	})

	// ── Me ──
	private("GET /v1/me", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.User.GetMe(r.Context(), actor(r))
		reply(w, r, http.StatusOK, out, err)
	})
	private("PATCH /v1/me", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.User.UpdateMe(r.Context(), actor(r), user.UpdateMeInput{})
		reply(w, r, http.StatusOK, out, err)
	})
	private("DELETE /v1/me", func(w http.ResponseWriter, r *http.Request) {
		err := s.User.DeleteMe(r.Context(), actor(r), user.DeleteMeInput{})
		reply(w, r, http.StatusNoContent, nil, err)
	})
	private("POST /v1/me/export", func(w http.ResponseWriter, r *http.Request) {
		err := s.User.RequestExport(r.Context(), actor(r))
		reply(w, r, http.StatusAccepted, nil, err)
	})
	private("GET /v1/me/export", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.User.GetExport(r.Context(), actor(r))
		reply(w, r, http.StatusOK, out, err)
	})
	private("GET /v1/me/stats", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		out, err := s.Expense.GetMyStats(r.Context(), actor(r), expense.MyStatsInput{Period: q.Get("period"), Date: q.Get("date"), WeekStart: q.Get("week_start")})
		reply(w, r, http.StatusOK, out, err)
	})

	// ── Trips ──
	private("GET /v1/trips", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		in := trip.ListTripsInput{Group: q.Get("group"), Cursor: q.Get("cursor")}
		var ok bool
		if in.Archived, ok = queryBool(w, r, "archived"); !ok {
			return
		}
		if in.Favorite, ok = queryBool(w, r, "favorite"); !ok {
			return
		}
		if in.Limit, ok = queryInt(w, r, "limit"); !ok {
			return
		}
		out, err := s.Trip.ListTrips(r.Context(), actor(r), in)
		reply(w, r, http.StatusOK, out, err)
	})
	private("POST /v1/trips", func(w http.ResponseWriter, r *http.Request) {
		var in trip.CreateTripInput
		if !decode(w, r, &in) {
			return
		}
		out, created, err := s.Trip.CreateTrip(r.Context(), actor(r), in)
		reply(w, r, createdStatus(created), out, err) // 200 on idempotent replay
	})
	private("GET /v1/trips/{tripId}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		out, err := s.Trip.GetTrip(r.Context(), actor(r), trip.TripRef{TripID: id})
		reply(w, r, http.StatusOK, out, err)
	})
	private("PATCH /v1/trips/{tripId}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		in := trip.UpdateTripInput{TripID: id}
		if !decode(w, r, &in) {
			return
		}
		out, err := s.Trip.UpdateTrip(r.Context(), actor(r), in)
		reply(w, r, http.StatusOK, out, err)
	})
	private("DELETE /v1/trips/{tripId}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		err := s.Trip.DeleteTrip(r.Context(), actor(r), trip.TripRef{TripID: id})
		reply(w, r, http.StatusNoContent, nil, err)
	})
	private("PUT /v1/trips/{tripId}/favorite", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		err := s.Trip.FavoriteTrip(r.Context(), actor(r), trip.TripRef{TripID: id})
		reply(w, r, http.StatusNoContent, nil, err)
	})
	private("DELETE /v1/trips/{tripId}/favorite", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		err := s.Trip.UnfavoriteTrip(r.Context(), actor(r), trip.TripRef{TripID: id})
		reply(w, r, http.StatusNoContent, nil, err)
	})
	private("POST /v1/trips/{tripId}/start", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		out, err := s.Trip.StartTrip(r.Context(), actor(r), trip.TripRef{TripID: id})
		reply(w, r, http.StatusOK, out, err)
	})
	private("POST /v1/trips/{tripId}/end", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		out, err := s.Trip.EndTrip(r.Context(), actor(r), trip.TripRef{TripID: id})
		reply(w, r, http.StatusOK, out, err)
	})
	private("POST /v1/trips/{tripId}/reopen", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		out, err := s.Trip.ReopenTrip(r.Context(), actor(r), trip.TripRef{TripID: id})
		reply(w, r, http.StatusOK, out, err)
	})
	private("POST /v1/trips/{tripId}/archive", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		out, err := s.Trip.ArchiveTrip(r.Context(), actor(r), trip.TripRef{TripID: id})
		reply(w, r, http.StatusOK, out, err)
	})
	private("POST /v1/trips/{tripId}/unarchive", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		out, err := s.Trip.UnarchiveTrip(r.Context(), actor(r), trip.TripRef{TripID: id})
		reply(w, r, http.StatusOK, out, err)
	})
	private("GET /v1/trips/{tripId}/fx-rates", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		out, err := s.Trip.GetFxRates(r.Context(), actor(r), trip.TripRef{TripID: id})
		reply(w, r, http.StatusOK, out, err)
	})
	private("PUT /v1/trips/{tripId}/fx-rates", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		in := trip.UpdateFxRatesInput{TripID: id}
		if !decode(w, r, &in) {
			return
		}
		out, err := s.Trip.UpdateFxRates(r.Context(), actor(r), in)
		reply(w, r, http.StatusOK, out, err)
	})
	private("GET /v1/fx/reference", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.Trip.GetFxReference(r.Context(), actor(r))
		reply(w, r, http.StatusOK, out, err)
	})

	// ── Members ──
	private("GET /v1/trips/{tripId}/members", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		out, err := s.Trip.ListMembers(r.Context(), actor(r), trip.TripRef{TripID: id})
		reply(w, r, http.StatusOK, out, err)
	})
	private("POST /v1/trips/{tripId}/members", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		in := trip.AddPlaceholderInput{TripID: id}
		if !decode(w, r, &in) {
			return
		}
		out, created, err := s.Trip.AddPlaceholder(r.Context(), actor(r), in)
		reply(w, r, createdStatus(created), out, err) // 200 on idempotent replay
	})
	private("PATCH /v1/trips/{tripId}/members/{memberId}", func(w http.ResponseWriter, r *http.Request) {
		tripID, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		memberID, ok := pathID(w, r, "memberId")
		if !ok {
			return
		}
		in := trip.UpdateMemberInput{TripID: tripID, MemberID: memberID}
		if !decode(w, r, &in) {
			return
		}
		out, err := s.Trip.UpdateMember(r.Context(), actor(r), in)
		reply(w, r, http.StatusOK, out, err)
	})
	private("DELETE /v1/trips/{tripId}/members/{memberId}", func(w http.ResponseWriter, r *http.Request) {
		tripID, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		memberID, ok := pathID(w, r, "memberId")
		if !ok {
			return
		}
		err := s.Trip.RemoveMember(r.Context(), actor(r), trip.MemberRef{TripID: tripID, MemberID: memberID})
		reply(w, r, http.StatusNoContent, nil, err)
	})
	private("POST /v1/trips/{tripId}/leave", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		err := s.Trip.LeaveTrip(r.Context(), actor(r), trip.TripRef{TripID: id})
		reply(w, r, http.StatusNoContent, nil, err)
	})
	private("POST /v1/trips/{tripId}/transfer-owner", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		in := trip.TransferOwnerInput{TripID: id}
		if !decode(w, r, &in) {
			return
		}
		err := s.Trip.TransferOwner(r.Context(), actor(r), in)
		reply(w, r, http.StatusNoContent, nil, err)
	})
	private("POST /v1/trips/{tripId}/members/{memberId}/link", func(w http.ResponseWriter, r *http.Request) {
		tripID, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		memberID, ok := pathID(w, r, "memberId")
		if !ok {
			return
		}
		in := trip.MergePlaceholderInput{TripID: tripID, MemberID: memberID}
		if !decode(w, r, &in) {
			return
		}
		err := s.Trip.MergePlaceholder(r.Context(), actor(r), in)
		reply(w, r, http.StatusOK, nil, err)
	})
	private("POST /v1/trips/{tripId}/members/{memberId}/unassign", func(w http.ResponseWriter, r *http.Request) {
		tripID, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		memberID, ok := pathID(w, r, "memberId")
		if !ok {
			return
		}
		out, err := s.Trip.UnassignMember(r.Context(), actor(r), trip.MemberRef{TripID: tripID, MemberID: memberID})
		reply(w, r, http.StatusOK, out, err)
	})

	// ── Join ──
	private("GET /v1/trips/{tripId}/join-link", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		out, err := s.Trip.GetJoinLink(r.Context(), actor(r), trip.TripRef{TripID: id})
		reply(w, r, http.StatusOK, out, err)
	})
	private("GET /v1/join/{token}", func(w http.ResponseWriter, r *http.Request) {
		token := r.PathValue("token")
		if !joinToken(token) {
			httpx.WriteError(w, r, apperr.New(apperr.JoinLinkInvalid, "join link is invalid"))
			return
		}
		out, err := s.Trip.PreviewJoin(r.Context(), actor(r), trip.JoinTokenRef{Token: token})
		reply(w, r, http.StatusOK, out, err)
	})
	private("POST /v1/join/{token}/requests", func(w http.ResponseWriter, r *http.Request) {
		token := r.PathValue("token")
		if !joinToken(token) {
			httpx.WriteError(w, r, apperr.New(apperr.JoinLinkInvalid, "join link is invalid"))
			return
		}
		in := trip.CreateJoinRequestInput{Token: token}
		if !decode(w, r, &in) {
			return
		}
		out, err := s.Trip.CreateJoinRequest(r.Context(), actor(r), in)
		reply(w, r, http.StatusCreated, out, err)
	})
	private("GET /v1/trips/{tripId}/join-requests", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		out, err := s.Trip.ListJoinRequests(r.Context(), actor(r), trip.ListJoinRequestsInput{TripID: id, Status: r.URL.Query().Get("status")})
		reply(w, r, http.StatusOK, out, err)
	})
	private("DELETE /v1/join-requests/{requestId}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "requestId")
		if !ok {
			return
		}
		err := s.Trip.CancelJoinRequest(r.Context(), actor(r), trip.JoinRequestRef{RequestID: id})
		reply(w, r, http.StatusNoContent, nil, err)
	})
	private("POST /v1/join-requests/{requestId}/approve", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "requestId")
		if !ok {
			return
		}
		out, err := s.Trip.ApproveJoinRequest(r.Context(), actor(r), trip.JoinRequestRef{RequestID: id})
		reply(w, r, http.StatusOK, out, err)
	})
	private("POST /v1/join-requests/{requestId}/reject", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "requestId")
		if !ok {
			return
		}
		err := s.Trip.RejectJoinRequest(r.Context(), actor(r), trip.JoinRequestRef{RequestID: id})
		reply(w, r, http.StatusNoContent, nil, err)
	})

	// ── Itinerary ──
	private("GET /v1/trips/{tripId}/itinerary", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		// Sau 1.0.0: merge visited_place_ids from checkin here (BACKEND §2.2 cross-domain read).
		out, err := s.Itinerary.GetItinerary(r.Context(), actor(r), itinerary.TripRef{TripID: id})
		reply(w, r, http.StatusOK, out, err)
	})
	private("POST /v1/trips/{tripId}/days", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		out, err := s.Itinerary.AddDay(r.Context(), actor(r), itinerary.TripRef{TripID: id})
		reply(w, r, http.StatusCreated, out, err)
	})
	private("PATCH /v1/trips/{tripId}/days/{dayId}", func(w http.ResponseWriter, r *http.Request) {
		tripID, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		dayID, ok := pathID(w, r, "dayId")
		if !ok {
			return
		}
		in := itinerary.UpdateDayInput{TripID: tripID, DayID: dayID}
		if !decode(w, r, &in) {
			return
		}
		out, err := s.Itinerary.UpdateDay(r.Context(), actor(r), in)
		reply(w, r, http.StatusOK, out, err)
	})
	private("POST /v1/trips/{tripId}/places", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		in := itinerary.CreatePlaceInput{TripID: id}
		if !decode(w, r, &in) {
			return
		}
		out, created, err := s.Itinerary.CreatePlace(r.Context(), actor(r), in)
		reply(w, r, createdStatus(created), out, err) // 200 on idempotent replay
	})
	private("PATCH /v1/places/{placeId}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "placeId")
		if !ok {
			return
		}
		in := itinerary.UpdatePlaceInput{PlaceID: id}
		if !decode(w, r, &in) {
			return
		}
		out, err := s.Itinerary.UpdatePlace(r.Context(), actor(r), in)
		reply(w, r, http.StatusOK, out, err)
	})
	private("DELETE /v1/places/{placeId}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "placeId")
		if !ok {
			return
		}
		version, ok := queryInt(w, r, "version")
		if !ok {
			return
		}
		if version < 1 {
			httpx.WriteError(w, r, apperr.Validation(map[string]string{"version": "required, >= 1"}))
			return
		}
		err := s.Itinerary.DeletePlace(r.Context(), actor(r), itinerary.DeletePlaceInput{PlaceID: id, Version: version})
		reply(w, r, http.StatusNoContent, nil, err)
	})
	private("PUT /v1/places/{placeId}/vote", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "placeId")
		if !ok {
			return
		}
		err := s.Itinerary.VotePlace(r.Context(), actor(r), itinerary.PlaceRef{PlaceID: id, ClientAt: clientAt(r)})
		reply(w, r, http.StatusNoContent, nil, err)
	})
	private("DELETE /v1/places/{placeId}/vote", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "placeId")
		if !ok {
			return
		}
		err := s.Itinerary.UnvotePlace(r.Context(), actor(r), itinerary.PlaceRef{PlaceID: id, ClientAt: clientAt(r)})
		reply(w, r, http.StatusNoContent, nil, err)
	})
	private("GET /v1/trips/{tripId}/budget", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		out, err := s.Itinerary.GetBudget(r.Context(), actor(r), itinerary.TripRef{TripID: id})
		reply(w, r, http.StatusOK, out, err)
	})

	// ── Expenses ──
	private("GET /v1/trips/{tripId}/expenses", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		q := r.URL.Query()
		in := expense.ListExpensesInput{TripID: id, Category: q.Get("category"), Cursor: q.Get("cursor")}
		if v := q.Get("payer"); v != "" {
			p, err := uuid.Parse(v)
			if err != nil {
				httpx.WriteError(w, r, apperr.Validation(map[string]string{"payer": "must be a UUID"}))
				return
			}
			in.Payer = &p
		}
		switch q.Get("involves") {
		case "":
		case "me":
			in.InvolvesMe = true
		default:
			httpx.WriteError(w, r, apperr.Validation(map[string]string{"involves": "must be me"}))
			return
		}
		if in.Limit, ok = queryInt(w, r, "limit"); !ok {
			return
		}
		out, err := s.Expense.ListExpenses(r.Context(), actor(r), in)
		reply(w, r, http.StatusOK, out, err)
	})
	private("POST /v1/trips/{tripId}/expenses", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		in := expense.CreateExpenseInput{TripID: id, ClientAt: clientAt(r)}
		if !decode(w, r, &in) {
			return
		}
		out, created, err := s.Expense.CreateExpense(r.Context(), actor(r), in)
		reply(w, r, createdStatus(created), out, err) // 200 on idempotent replay
	})
	private("GET /v1/expenses/{expenseId}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "expenseId")
		if !ok {
			return
		}
		out, err := s.Expense.GetExpense(r.Context(), actor(r), expense.ExpenseRef{ExpenseID: id})
		reply(w, r, http.StatusOK, out, err)
	})
	private("PATCH /v1/expenses/{expenseId}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "expenseId")
		if !ok {
			return
		}
		in := expense.UpdateExpenseInput{ExpenseID: id, ClientAt: clientAt(r)}
		if !decode(w, r, &in) {
			return
		}
		out, err := s.Expense.UpdateExpense(r.Context(), actor(r), in)
		reply(w, r, http.StatusOK, out, err)
	})
	private("DELETE /v1/expenses/{expenseId}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "expenseId")
		if !ok {
			return
		}
		version, ok := queryInt(w, r, "version")
		if !ok {
			return
		}
		err := s.Expense.DeleteExpense(r.Context(), actor(r), expense.DeleteExpenseInput{ExpenseID: id, Version: version, ClientAt: clientAt(r)})
		reply(w, r, http.StatusNoContent, nil, err)
	})
	private("GET /v1/expenses/{expenseId}/revisions", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "expenseId")
		if !ok {
			return
		}
		out, err := s.Expense.ListRevisions(r.Context(), actor(r), expense.ExpenseRef{ExpenseID: id})
		reply(w, r, http.StatusOK, out, err)
	})
	private("POST /v1/expenses/preview-split", func(w http.ResponseWriter, r *http.Request) {
		var in expense.SplitRequest // body is read: SplitRequest already mirrors SplitPreviewRequest
		if !decode(w, r, &in) {
			return
		}
		out, err := s.Expense.PreviewSplit(r.Context(), actor(r), in)
		reply(w, r, http.StatusOK, out, err)
	})
	private("GET /v1/trips/{tripId}/expense-summary", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		out, err := s.Expense.GetSummary(r.Context(), actor(r), expense.TripRef{TripID: id})
		reply(w, r, http.StatusOK, out, err)
	})
	private("GET /v1/trips/{tripId}/expense-stats", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		out, err := s.Expense.GetStats(r.Context(), actor(r), expense.TripRef{TripID: id})
		if err == nil { // estimated budget comes from Itinerary (FR-EXP-22, FR-MAP-21): composed here, BACKEND §2.2
			var b itinerary.TripBudget
			b, err = s.Itinerary.GetBudget(r.Context(), actor(r), itinerary.TripRef{TripID: id})
			out.EstimatedBudget = b.Total
		}
		reply(w, r, http.StatusOK, out, err)
	})

	// ── Settlements ──
	private("GET /v1/trips/{tripId}/balances", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		out, err := s.Settlement.GetBalances(r.Context(), actor(r), settlement.TripRef{TripID: id})
		reply(w, r, http.StatusOK, out, err)
	})
	private("GET /v1/trips/{tripId}/balances/{memberId}/breakdown", func(w http.ResponseWriter, r *http.Request) {
		tripID, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		memberID, ok := pathID(w, r, "memberId")
		if !ok {
			return
		}
		out, err := s.Settlement.GetBalanceBreakdown(r.Context(), actor(r), settlement.MemberRef{TripID: tripID, MemberID: memberID})
		reply(w, r, http.StatusOK, out, err)
	})
	private("GET /v1/trips/{tripId}/settlements", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		preview, ok := queryBool(w, r, "preview")
		if !ok {
			return
		}
		out, err := s.Settlement.GetPlan(r.Context(), actor(r), settlement.GetPlanInput{TripID: id, Preview: preview})
		reply(w, r, http.StatusOK, out, err)
	})
	private("POST /v1/settlements/{settlementId}/mark-paid", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "settlementId")
		if !ok {
			return
		}
		out, err := s.Settlement.MarkPaid(r.Context(), actor(r), settlement.SettlementRef{SettlementID: id})
		reply(w, r, http.StatusOK, out, err)
	})
	private("POST /v1/settlements/{settlementId}/unmark-paid", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "settlementId")
		if !ok {
			return
		}
		out, err := s.Settlement.UnmarkPaid(r.Context(), actor(r), settlement.SettlementRef{SettlementID: id})
		reply(w, r, http.StatusOK, out, err)
	})
	private("POST /v1/trips/{tripId}/report.pdf", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		out, err := s.Settlement.RequestReport(r.Context(), actor(r), settlement.TripRef{TripID: id})
		reply(w, r, http.StatusAccepted, out, err)
	})
	private("GET /v1/reports/{jobId}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "jobId")
		if !ok {
			return
		}
		out, err := s.Settlement.GetReport(r.Context(), actor(r), settlement.ReportRef{JobID: id})
		reply(w, r, http.StatusOK, out, err)
	})

	// ── History ──
	private("GET /v1/trips/{tripId}/history", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		q := r.URL.Query()
		in := history.ListInput{TripID: id, Category: q.Get("category"), Cursor: q.Get("cursor")}
		if v := q.Get("member"); v != "" {
			m, err := uuid.Parse(v)
			if err != nil {
				httpx.WriteError(w, r, apperr.Validation(map[string]string{"member": "must be a UUID"}))
				return
			}
			in.Member = &m
		}
		if in.Limit, ok = queryInt(w, r, "limit"); !ok {
			return
		}
		out, err := s.History.List(r.Context(), actor(r), in)
		reply(w, r, http.StatusOK, out, err)
	})

	// ── Chat ──
	private("PUT /v1/trips/{tripId}/chat", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		in := trip.SetChatInput{TripID: id}
		if !decode(w, r, &in) {
			return
		}
		out, err := s.Trip.SetChat(r.Context(), actor(r), in)
		reply(w, r, http.StatusOK, out, err)
	})
	private("GET /v1/trips/{tripId}/messages", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		in := chat.ListInput{TripID: id, Cursor: r.URL.Query().Get("cursor")}
		if in.Limit, ok = queryInt(w, r, "limit"); !ok {
			return
		}
		if r.URL.Query().Has("limit") && in.Limit == 0 {
			httpx.WriteError(w, r, apperr.Validation(map[string]string{"limit": "must be 1-50"}))
			return
		}
		out, err := s.Chat.List(r.Context(), actor(r), in)
		reply(w, r, http.StatusOK, out, err)
	})
	private("POST /v1/trips/{tripId}/messages", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		// Before the transaction (CHAT.md §6.3); keyed by user + trip = member + trip.
		if !messages.allow(actor(r).UserID.String() + ":" + id.String()) {
			httpx.WriteError(w, r, apperr.New(apperr.RateLimited, "too many messages, try again in a minute"))
			return
		}
		in := chat.SendInput{TripID: id}
		if !decode(w, r, &in) {
			return
		}
		out, created, err := s.Chat.Send(r.Context(), actor(r), in)
		reply(w, r, createdStatus(created), out, err) // 200 on idempotent replay
	})

	// ── Prep (SCR-036) ──
	private("POST /v1/trips/{tripId}/prep-items", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		in := prep.CreateInput{TripID: id}
		if !decode(w, r, &in) {
			return
		}
		out, created, err := s.Prep.Create(r.Context(), actor(r), in)
		reply(w, r, createdStatus(created), out, err) // 200 on idempotent replay
	})
	private("PATCH /v1/prep-items/{itemId}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "itemId")
		if !ok {
			return
		}
		in := prep.UpdateInput{ItemID: id}
		if !decode(w, r, &in) {
			return
		}
		out, err := s.Prep.Update(r.Context(), actor(r), in)
		reply(w, r, http.StatusOK, out, err)
	})
	private("DELETE /v1/prep-items/{itemId}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "itemId")
		if !ok {
			return
		}
		err := s.Prep.Delete(r.Context(), actor(r), prep.ItemRef{ItemID: id})
		reply(w, r, http.StatusNoContent, nil, err)
	})
	private("PUT /v1/prep-items/{itemId}/done", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "itemId")
		if !ok {
			return
		}
		out, err := s.Prep.SetDone(r.Context(), actor(r), prep.ItemRef{ItemID: id, ClientAt: clientAt(r)})
		reply(w, r, http.StatusOK, out, err)
	})
	private("DELETE /v1/prep-items/{itemId}/done", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "itemId")
		if !ok {
			return
		}
		out, err := s.Prep.SetUndone(r.Context(), actor(r), prep.ItemRef{ItemID: id})
		reply(w, r, http.StatusOK, out, err)
	})
	private("PUT /v1/prep-items/{itemId}/assignee", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "itemId")
		if !ok {
			return
		}
		in := prep.AssignInput{ItemID: id}
		if !decode(w, r, &in) {
			return
		}
		out, err := s.Prep.Assign(r.Context(), actor(r), in)
		reply(w, r, http.StatusOK, out, err)
	})

	// ── Sync ──
	private("GET /v1/trips/{tripId}/changes", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r, "tripId")
		if !ok {
			return
		}
		in := sync.GetChangesInput{TripID: id}
		if v := r.URL.Query().Get("since"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				httpx.WriteError(w, r, apperr.Validation(map[string]string{"since": "must be an integer"}))
				return
			}
			in.Since = &n
		}
		var ok2 bool
		if in.Limit, ok2 = queryInt(w, r, "limit"); !ok2 {
			return
		}
		if r.URL.Query().Has("limit") && in.Limit == 0 {
			httpx.WriteError(w, r, apperr.Validation(map[string]string{"limit": "must be 1-500"}))
			return
		}
		out, err := s.Sync.GetChanges(r.Context(), actor(r), in)
		reply(w, r, http.StatusOK, out, err)
	})
	// WSS /v1/ws is described in openapi info, not in paths (BACKEND §8, BACKEND_CONTRACTS §9.6).
	private("GET /v1/ws", s.Realtime.ServeWS)

	// Unknown /v1 path: the error envelope instead of net/http's plain-text 404.
	mux.HandleFunc("/v1/", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteError(w, r, apperr.New(apperr.NotFound, "no such endpoint"))
	})
}
