package rpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/proto"

	"github.com/caredai/gstor/apps/server/internal/api"
)

// ErrorDomain is the domain of the google.rpc.ErrorInfo details; their
// reason is the gstor error code.
const ErrorDomain = "gstor"

// codeOfStatus maps the HTTP status of a gstor error to the Connect code
// whose HTTP status is closest.
func codeOfStatus(status int) connect.Code {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity,
		http.StatusRequestedRangeNotSatisfiable, http.StatusLengthRequired:
		return connect.CodeInvalidArgument
	case http.StatusUnauthorized:
		return connect.CodeUnauthenticated
	case http.StatusForbidden:
		return connect.CodePermissionDenied
	case http.StatusNotFound:
		return connect.CodeNotFound
	case http.StatusConflict:
		return connect.CodeAlreadyExists
	case http.StatusPreconditionFailed, http.StatusLocked:
		return connect.CodeFailedPrecondition
	case http.StatusTooManyRequests:
		return connect.CodeResourceExhausted
	case 499:
		return connect.CodeCanceled
	case http.StatusNotImplemented, http.StatusMethodNotAllowed:
		return connect.CodeUnimplemented
	case http.StatusServiceUnavailable:
		return connect.CodeUnavailable
	case http.StatusGatewayTimeout:
		return connect.CodeDeadlineExceeded
	}
	return connect.CodeInternal
}

// Error converts err to a Connect error carrying an ErrorInfo whose
// reason is the gstor code and whose metadata hold the HTTP status and
// the resource. Server errors are logged.
func Error(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	ce := api.AsCoreError(err)
	if ce.Status >= 500 {
		attrs := []any{"error", err}
		if r := api.FromContext(ctx); r != nil {
			attrs = append(attrs, "request_id", r.ID)
		}
		slog.ErrorContext(ctx, "rpc failed", attrs...)
	}
	out := connect.NewError(codeOfStatus(ce.Status), ce.Message)
	info := &errdetails.ErrorInfo{
		Reason:   string(ce.Code),
		Domain:   ErrorDomain,
		Metadata: map[string]string{"http_status": strconv.Itoa(ce.Status)},
	}
	if ce.Resource != "" {
		info.Metadata["resource"] = ce.Resource
	}
	if d, err := connectproto.NewErrorDetail(info); err == nil {
		out = out.WithDetail(d)
	}
	return out
}

// Errors converts every handler error with Error.
func Errors() connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			return Error(ctx, next(ctx, spec, stream))
		}
	}
}

// Validate checks every request message with protovalidate and rejects an
// invalid one with InvalidArgument and a BadRequest detail.
func Validate(v protovalidate.Validator) connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			return next(ctx, spec, &validatingStream{ServerStream: stream, v: v})
		}
	}
}

type validatingStream struct {
	connect.ServerStream
	v protovalidate.Validator
}

func (s *validatingStream) Receive(msg any) error {
	if err := s.ServerStream.Receive(msg); err != nil {
		return err
	}
	m, ok := msg.(proto.Message)
	if !ok {
		return nil
	}
	err := s.v.Validate(m)
	if err == nil {
		return nil
	}
	ve, ok := errors.AsType[*protovalidate.ValidationError](err)
	if !ok {
		return connect.NewError(connect.CodeInternal, "request validation failed").WithCause(err)
	}
	e := connect.NewError(connect.CodeInvalidArgument, "invalid request")
	br := &errdetails.BadRequest{}
	for _, v := range ve.Violations {
		br.FieldViolations = append(br.FieldViolations, &errdetails.BadRequest_FieldViolation{
			Field: protovalidate.FieldPathString(v.Proto.GetField()), Reason: v.Proto.GetRuleId(), Description: v.Proto.GetMessage(),
		})
	}
	if d, err := connectproto.NewErrorDetail(br); err == nil {
		e = e.WithDetail(d)
	}
	if d, err := connectproto.NewErrorDetail(&errdetails.ErrorInfo{
		Reason: "InvalidRequest", Domain: ErrorDomain,
		Metadata: map[string]string{"http_status": "400"},
	}); err == nil {
		e = e.WithDetail(d)
	}
	return e
}

// Recover turns a handler panic into an Internal error and logs it.
func Recover() connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) (err error) {
			defer func() {
				if p := recover(); p != nil {
					slog.ErrorContext(ctx, "rpc: panic", "procedure", spec.Procedure, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
					err = connect.NewError(connect.CodeInternal, "internal error")
				}
			}()
			return next(ctx, spec, stream)
		}
	}
}
