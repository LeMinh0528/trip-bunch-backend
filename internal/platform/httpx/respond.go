package httpx

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"tripbunch/backend/internal/platform/apperr"
)

type errorBody struct {
	Error errorPayload `json:"error"`
}

type errorPayload struct {
	Code    apperr.Code    `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

// WriteJSON writes v with status. v == nil writes no body (204, 202 without payload).
func WriteJSON(w http.ResponseWriter, status int, v any) {
	if v == nil {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("write json", "err", err)
	}
}

// WriteError maps err to the envelope {"error":{code,message,details}} (BACKEND_CONTRACTS §1).
// Anything that is not an *apperr.Error is logged and hidden behind a generic 500.
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	e, ok := apperr.As(err)
	if !ok {
		slog.ErrorContext(r.Context(), "internal error", "request_id", RequestIDFrom(r.Context()), "err", err)
		e = apperr.New(apperr.Internal, "internal error")
	}
	WriteJSON(w, e.Code.HTTPStatus(), errorBody{Error: errorPayload{Code: e.Code, Message: e.Message, Details: e.Details}})
}
