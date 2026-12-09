package sigv4

import "fmt"

// Code is the S3 error code of a signature failure.
type Code string

// The error codes the package returns; they are the S3 codes the server
// answers with.
const (
	// CodeInvalidSignature reports a malformed or unsupported signature.
	CodeInvalidSignature Code = "InvalidSignature"
	// CodeSignatureDoesNotMatch reports a well-formed signature that does
	// not match the one computed by the server.
	CodeSignatureDoesNotMatch Code = "SignatureDoesNotMatch"
	// CodeRequestTimeTooSkewed reports a request date too far from the
	// server's clock.
	CodeRequestTimeTooSkewed Code = "RequestTimeTooSkewed"
	// CodeExpiredToken reports an expired presigned URL or POST policy.
	CodeExpiredToken Code = "ExpiredToken"
	// CodeAccessDenied reports credentials that are not the server's, or a
	// POST policy condition that the form does not satisfy.
	CodeAccessDenied Code = "AccessDenied"
	// CodeInvalidRequest reports a malformed aws-chunked body.
	CodeInvalidRequest Code = "InvalidRequest"
	// CodeEntityTooLarge reports a chunk or chunk header over its limit.
	CodeEntityTooLarge Code = "EntityTooLarge"
)

// Error is a signature verification failure.
type Error struct {
	Code    Code
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

// Is reports whether target is an *Error with the same code, so that
// errors.Is(err, &Error{Code: CodeAccessDenied}) matches any message.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Code == e.Code && (t.Message == "" || t.Message == e.Message)
}

func newError(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}
