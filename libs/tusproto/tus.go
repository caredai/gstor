package tusproto

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Version is the only protocol version gstor speaks.
const Version = "1.0.0"

// Extensions are the protocol extensions gstor implements, as announced in
// Tus-Extension.
var Extensions = []string{"creation", "creation-with-upload", "termination", "expiration"}

// Protocol headers.
const (
	HeaderResumable         = "Tus-Resumable"
	HeaderVersion           = "Tus-Version"
	HeaderExtension         = "Tus-Extension"
	HeaderMaxSize           = "Tus-Max-Size"
	HeaderUploadOffset      = "Upload-Offset"
	HeaderUploadLength      = "Upload-Length"
	HeaderUploadDeferLength = "Upload-Defer-Length"
	HeaderUploadMetadata    = "Upload-Metadata"
	HeaderUploadExpires     = "Upload-Expires"
	HeaderUploadConcat      = "Upload-Concat"
	HeaderMethodOverride    = "X-HTTP-Method-Override"
	HeaderComplete          = "Tus-Complete"
)

// gstor headers on TUS responses.
const (
	HeaderObjectID        = "Gstor-Object-Id"
	HeaderObjectVersionID = "Gstor-Object-Version-Id"
	// HeaderSignature carries the token of a signed upload URL.
	HeaderSignature = "X-Signature"
	// HeaderUpsert asks to overwrite an existing object.
	HeaderUpsert = "X-Upsert"
)

// ContentTypeOffset is the media type of PATCH bodies.
const ContentTypeOffset = "application/offset+octet-stream"

// MaxAge is the Access-Control-Max-Age of preflight responses, in seconds.
const MaxAge = 86400

// Methods are the methods the protocol uses.
var Methods = []string{http.MethodPost, http.MethodHead, http.MethodPatch, http.MethodOptions, http.MethodDelete}

// AllowedHeaders are the request headers CORS lets clients send.
var AllowedHeaders = []string{
	"Authorization", "Content-Type", "Location", HeaderExtension, HeaderMaxSize, HeaderResumable, HeaderVersion,
	HeaderUploadConcat, HeaderUploadDeferLength, HeaderUploadLength, HeaderUploadMetadata, HeaderUploadOffset,
	HeaderMethodOverride, "X-Requested-With", "X-Forwarded-Host", "X-Forwarded-Proto", "Forwarded",
	HeaderUpsert, HeaderUploadExpires, "ApiKey", HeaderSignature,
}

// ExposedHeaders are the response headers CORS lets clients read.
var ExposedHeaders = []string{
	"Authorization", "Content-Type", "Location", HeaderExtension, HeaderMaxSize, HeaderResumable, HeaderVersion,
	HeaderUploadConcat, HeaderUploadDeferLength, HeaderUploadLength, HeaderUploadMetadata, HeaderUploadOffset,
	HeaderMethodOverride, "X-Requested-With", "X-Forwarded-Host", "X-Forwarded-Proto", "Forwarded",
	HeaderObjectID, HeaderObjectVersionID,
}

// Error is a protocol error with the status and body to answer with.
type Error struct {
	Status int
	Body   string
}

func (e *Error) Error() string { return strings.TrimSpace(e.Body) }

// Protocol errors, with the bodies @tus/server answers.
var (
	ErrMissingOffset    = &Error{http.StatusForbidden, "Upload-Offset header required\n"}
	ErrInvalidMediaType = &Error{http.StatusForbidden, "Content-Type header required\n"}
	ErrNotFound         = &Error{http.StatusNotFound, "The file for this url was not found\n"}
	ErrOffsetConflict   = &Error{http.StatusConflict, "Upload-Offset conflict\n"}
	ErrGone             = &Error{http.StatusGone, "The file for this url no longer exists\n"}
	ErrSizeExceeded     = &Error{http.StatusRequestEntityTooLarge, "upload's size exceeded\n"}
	ErrMaxSizeExceeded  = &Error{http.StatusRequestEntityTooLarge, "Maximum size exceeded\n"}
	ErrInvalidLength    = &Error{http.StatusBadRequest, "Upload-Length or Upload-Defer-Length header required\n"}
	ErrInvalidMetadata  = &Error{http.StatusBadRequest, "Upload-Metadata is invalid. It MUST consist of one or more comma-separated key-value pairs. The key and value MUST be separated by a space. The key MUST NOT contain spaces and commas and MUST NOT be empty. The key SHOULD be ASCII encoded and the value MUST be Base64 encoded. All keys MUST be unique"}
	ErrCompleted        = &Error{http.StatusBadRequest, "Cannot terminate an already completed upload"}
	ErrLockTimeout      = &Error{http.StatusInternalServerError, "failed to acquire lock before timeout"}
	ErrAborted          = &Error{http.StatusBadRequest, "Request aborted due to lock acquired"}
	ErrWrite            = &Error{http.StatusInternalServerError, "Something went wrong receiving the file\n"}
	ErrConcatenation    = &Error{http.StatusNotImplemented, "Concatenation extension is not (yet) supported. Disable parallel uploads in the tus client.\n"}
	ErrDeferLength      = &Error{http.StatusNotImplemented, "creation-defer-length extension is not (yet) supported.\n"}
	ErrUnsupported      = &Error{http.StatusPreconditionFailed, "Unsupported version\n"}
)

// ParseSize reads an Upload-Length or Upload-Offset value: a non-negative
// decimal integer without sign or leading spaces.
func ParseSize(value string) (int64, bool) {
	if value == "" || len(value) > 19 {
		return 0, false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(value, 10, 64)
	return n, err == nil
}

// FormatExpires formats an Upload-Expires value.
func FormatExpires(t time.Time) string { return t.UTC().Format(http.TimeFormat) }

// CacheControl turns the cacheControl upload metadata into a Cache-Control
// value: a number of seconds becomes max-age, anything else no-cache.
func CacheControl(value string) string {
	digits := strings.TrimPrefix(value, "-")
	if digits == "" {
		return "no-cache"
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return "no-cache"
		}
	}
	return "max-age=" + value
}
