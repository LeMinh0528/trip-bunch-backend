// Package apperr is the typed business error returned by every domain service.
// The HTTP layer maps Code to a status and to the envelope {"error":{code,message,details}}
// (BACKEND_CONTRACTS §1, §1.1).
package apperr

import (
	"errors"
	"net/http"
)

type Code string

// Codes from BACKEND_CONTRACTS §1.1 / openapi ErrorCode.
const (
	Unauthenticated   Code = "UNAUTHENTICATED"
	ForbiddenRole     Code = "FORBIDDEN_ROLE"
	NotFound          Code = "NOT_FOUND"
	ValidationFailed  Code = "VALIDATION_FAILED"
	VersionConflict   Code = "VERSION_CONFLICT"
	TripLocked        Code = "TRIP_LOCKED"
	InvalidTransition Code = "INVALID_TRANSITION"
	JoinLinkInvalid   Code = "JOIN_LINK_INVALID"
	MemberHasBalance  Code = "MEMBER_HAS_BALANCE"
	SplitSumMismatch  Code = "SPLIT_SUM_MISMATCH"
	PlaceholderTaken  Code = "PLACEHOLDER_TAKEN"
	IdentityInUse     Code = "IDENTITY_IN_USE"
	CursorExpired     Code = "CURSOR_EXPIRED"
	UpgradeRequired   Code = "UPGRADE_REQUIRED"
	RateLimited       Code = "RATE_LIMITED"

	// Not in BACKEND_CONTRACTS §1.1 / openapi ErrorCode yet: add them there before release.
	Internal       Code = "INTERNAL"
	NotImplemented Code = "NOT_IMPLEMENTED"
)

var statuses = map[Code]int{
	Unauthenticated:   http.StatusUnauthorized,
	ForbiddenRole:     http.StatusForbidden,
	NotFound:          http.StatusNotFound,
	ValidationFailed:  http.StatusUnprocessableEntity,
	VersionConflict:   http.StatusConflict,
	TripLocked:        http.StatusConflict,
	InvalidTransition: http.StatusConflict,
	JoinLinkInvalid:   http.StatusGone,
	MemberHasBalance:  http.StatusConflict,
	SplitSumMismatch:  http.StatusUnprocessableEntity,
	PlaceholderTaken:  http.StatusConflict,
	IdentityInUse:     http.StatusConflict,
	CursorExpired:     http.StatusGone,
	UpgradeRequired:   http.StatusUpgradeRequired,
	RateLimited:       http.StatusTooManyRequests,
	Internal:          http.StatusInternalServerError,
	NotImplemented:    http.StatusNotImplemented,
}

// HTTPStatus returns the status for c; unknown codes are a programming error and map to 500.
func (c Code) HTTPStatus() int {
	if s, ok := statuses[c]; ok {
		return s
	}
	return http.StatusInternalServerError
}

// Error is safe to show to the client: Message and Details must never carry SQL or stack traces.
type Error struct {
	Code    Code
	Message string
	Details map[string]any
}

func (e *Error) Error() string { return string(e.Code) + ": " + e.Message }

func New(code Code, message string) *Error { return &Error{Code: code, Message: message} }

// Validation builds VALIDATION_FAILED with details {"fields": {field: reason}} (openapi ErrorResponse).
func Validation(fields map[string]string) *Error {
	return &Error{Code: ValidationFailed, Message: "invalid input", Details: map[string]any{"fields": fields}}
}

// NotImplementedYet is what every placeholder service method returns.
func NotImplementedYet(op string) *Error {
	return New(NotImplemented, op+" is not implemented yet")
}

// As extracts an *Error from err's chain.
func As(err error) (*Error, bool) {
	var e *Error
	ok := errors.As(err, &e)
	return e, ok
}
