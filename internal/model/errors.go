package model

import (
	"errors"
	"fmt"
	"net/http"
)

const (
	CodeNotFound          = "not_found"
	CodeRevisionConflict  = "revision_conflict"
	CodeSlugConflict      = "slug_conflict"
	CodeValidation        = "validation_error"
	CodeForbidden         = "forbidden"
	CodeUnauthenticated   = "unauthenticated"
	CodeSourceTooLarge    = "source_too_large"
	CodeIndexUnavailable  = "index_unavailable"
	CodeInternal          = "internal_error"
)

// Error is a structured application error with a stable code and HTTP status.
type Error struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Status  int            `json:"-"`
	Details map[string]any `json:"details,omitempty"`
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func NewError(code, message string, status int, details map[string]any) *Error {
	return &Error{Code: code, Message: message, Status: status, Details: details}
}

func ErrValidation(message string) *Error {
	return NewError(CodeValidation, message, http.StatusUnprocessableEntity, nil)
}

func ErrNotFound(message string) *Error {
	return NewError(CodeNotFound, message, http.StatusNotFound, nil)
}

func ErrForbidden(message string) *Error {
	if message == "" {
		message = "permission denied"
	}
	return NewError(CodeForbidden, message, http.StatusForbidden, nil)
}

func ErrUnauthenticated(message string) *Error {
	if message == "" {
		message = "authentication required"
	}
	return NewError(CodeUnauthenticated, message, http.StatusUnauthorized, nil)
}

func ErrSlugConflict(slug string) *Error {
	return NewError(CodeSlugConflict, "slug is already in use: "+slug, http.StatusConflict, map[string]any{"slug": slug})
}

func ErrRevisionConflict(currentRevision int, current any) *Error {
	details := map[string]any{"current_revision": currentRevision}
	if current != nil {
		details["current"] = current
	}
	return NewError(CodeRevisionConflict, "page revision does not match", http.StatusConflict, details)
}

func ErrIndexUnavailable(_ error) *Error {
	// Do not expose internal filesystem or Bleve errors to API clients; the
	// caller logs the underlying error server-side.
	return NewError(CodeIndexUnavailable, "search index is unavailable", http.StatusServiceUnavailable, nil)
}

// AsError converts any error to a structured *Error.
func AsError(err error) *Error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return NewError(CodeInternal, "internal server error", http.StatusInternalServerError, nil)
}

func InternalError(err error) *Error {
	details := map[string]any{}
	if err != nil {
		details["cause"] = err.Error()
	}
	return NewError(CodeInternal, "internal server error", http.StatusInternalServerError, details)
}
