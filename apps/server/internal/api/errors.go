package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/sigv4"
)

// ErrorBody is the JSON body of a data plane error.
type ErrorBody struct {
	Code     core.Code `json:"code"`
	Message  string    `json:"message"`
	Resource string    `json:"resource,omitempty"`
	// RequestID identifies the request in logs.
	RequestID string `json:"request_id,omitempty"`
}

// AsCoreError returns err as a *core.Error; unknown errors become
// InternalError, client cancellations RequestAborted-like
// InvalidRequest.
func AsCoreError(err error) *core.Error {
	if ce := core.AsError(err); ce != nil {
		return ce
	}
	if errors.Is(err, context.Canceled) {
		return &core.Error{Code: core.CodeInvalidRequest, Status: 499, Message: "The request was canceled", Err: err}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &core.Error{Code: core.CodeDatabaseTimeout, Status: http.StatusGatewayTimeout, Message: "The request timed out", Err: err}
	}
	return &core.Error{Code: core.CodeInternalError, Status: http.StatusInternalServerError, Message: "Internal Server Error", Err: err}
}

// WriteError writes err as an error body with its status and logs server
// errors.
func (e *Env) WriteError(w http.ResponseWriter, r *http.Request, err error) {
	ce := AsCoreError(err)
	id := ""
	if req := FromContext(r.Context()); req != nil {
		id = req.ID
	}
	if ce.Status >= 500 {
		e.Logger.ErrorContext(r.Context(), "request failed", "request_id", id, "method", r.Method, "path", r.URL.Path, "error", err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Del("Content-Length")
	w.WriteHeader(ce.Status)
	if r.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(ErrorBody{Code: ce.Code, Message: ce.Message, Resource: ce.Resource, RequestID: id})
}

// WriteJSON writes v as a JSON body with status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// FromSigV4 converts a signature error into a core error.
func FromSigV4(e *sigv4.Error) error {
	switch e.Code {
	case sigv4.CodeInvalidSignature:
		return core.InvalidSignature(e.Message).Wrap(e)
	case sigv4.CodeSignatureDoesNotMatch:
		return core.SignatureDoesNotMatch(e.Message).Wrap(e)
	case sigv4.CodeRequestTimeTooSkewed:
		return core.RequestTimeTooSkewed().Wrap(e)
	case sigv4.CodeExpiredToken:
		return core.ExpiredToken().Wrap(e)
	case sigv4.CodeAccessDenied:
		return core.AccessDenied(e.Message).Wrap(e)
	case sigv4.CodeEntityTooLarge:
		return &core.Error{Code: core.CodeEntityTooLarge, Status: http.StatusRequestEntityTooLarge, Message: e.Message, Err: e}
	}
	return core.InvalidRequest(e.Message).Wrap(e)
}
