package core

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
)

// Code is a stable error code. Codes follow Supabase Storage's names where
// they exist, and S3's where the S3 protocol defines one.
type Code string

// Error codes.
const (
	CodeNoSuchBucket                 Code = "NoSuchBucket"
	CodeNoSuchLifecycleConfiguration Code = "NoSuchLifecycleConfiguration"
	CodeNoSuchKey                    Code = "NoSuchKey"
	CodeNoSuchUpload                 Code = "NoSuchUpload"
	CodeInvalidJWT                   Code = "InvalidJWT"
	CodeInvalidRequest               Code = "InvalidRequest"
	CodeInvalidArgument              Code = "InvalidArgument"
	CodeMalformedXML                 Code = "MalformedXML"
	CodeIllegalVersioning            Code = "IllegalVersioningConfigurationException"
	CodeTenantNotFound               Code = "TenantNotFound"
	CodeEntityTooLarge               Code = "EntityTooLarge"
	CodeEntityTooSmall               Code = "EntityTooSmall"
	CodeInternalError                Code = "InternalError"
	CodeResourceAlreadyExists        Code = "ResourceAlreadyExists"
	CodeResourceNotEmpty             Code = "ResourceNotEmpty"
	CodeBucketNotEmpty               Code = "BucketNotEmpty"
	CodeBucketAlreadyOwnedByYou      Code = "BucketAlreadyOwnedByYou"
	CodeInvalidBucketName            Code = "InvalidBucketName"
	CodeInvalidKey                   Code = "InvalidKey"
	CodeInvalidRange                 Code = "InvalidRange"
	CodeInvalidMimeType              Code = "InvalidMimeType"
	CodeInvalidUploadID              Code = "InvalidUploadId"
	CodeKeyAlreadyExists             Code = "KeyAlreadyExists"
	CodeBucketAlreadyExists          Code = "BucketAlreadyExists"
	CodeDatabaseTimeout              Code = "DatabaseTimeout"
	CodeDatabaseReadOnly             Code = "DatabaseReadOnly"
	CodeDatabaseTransactionAborted   Code = "DatabaseTransactionAborted"
	CodeDatabaseInvalidObject        Code = "DatabaseInvalidObjectDefinition"
	CodeDatabaseSchemaMismatch       Code = "DatabaseSchemaMismatch"
	CodeInvalidSignature             Code = "InvalidSignature"
	CodeRequestTimeTooSkewed         Code = "RequestTimeTooSkewed"
	CodeExpiredToken                 Code = "ExpiredToken"
	CodeSignatureDoesNotMatch        Code = "SignatureDoesNotMatch"
	CodeAccessDenied                 Code = "AccessDenied"
	CodeResourceLocked               Code = "ResourceLocked"
	CodeResourceReferenced           Code = "ResourceReferenced"
	CodeDatabaseError                Code = "DatabaseError"
	CodeTransactionError             Code = "TransactionError"
	CodeMissingContentLength         Code = "MissingContentLength"
	CodeMissingParameter             Code = "MissingParameter"
	CodeInvalidParameter             Code = "InvalidParameter"
	CodeInvalidUploadSignature       Code = "InvalidUploadSignature"
	CodeLockTimeout                  Code = "LockTimeout"
	CodeS3Error                      Code = "S3Error"
	CodePreconditionFailed           Code = "PreconditionFailed"
	CodeInvalidAccessKeyID           Code = "InvalidAccessKeyId"
	CodeMaximumCredentialsLimit      Code = "MaximumCredentialsLimit"
	CodeBadDigest                    Code = "BadDigest"
	CodeInvalidDigest                Code = "InvalidDigest"
	CodeMissingPart                  Code = "MissingPart"
	CodeInvalidPart                  Code = "InvalidPart"
	CodeInvalidPartOrder             Code = "InvalidPartOrder"
	CodeSlowDown                     Code = "SlowDown"
	CodeTusError                     Code = "TusError"
	CodeAborted                      Code = "Aborted"
	CodeFeatureNotEnabled            Code = "FeatureNotEnabled"
	CodeNotSupported                 Code = "NotSupported"
	CodeNotImplemented               Code = "NotImplemented"
	CodeMethodNotAllowed             Code = "MethodNotAllowed"
	CodeNotModified                  Code = "NotModified"
)

// Error is a gstor error: a code, the HTTP status it answers with, and a
// message safe to show to clients. Err keeps the cause for logs.
type Error struct {
	Code     Code
	Status   int
	Message  string
	Resource string
	Err      error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return string(e.Code) + ": " + e.Message + ": " + e.Err.Error()
	}
	return string(e.Code) + ": " + e.Message
}

// Unwrap returns the cause.
func (e *Error) Unwrap() error { return e.Err }

// Is reports whether target is an *Error with the same code, so that
// errors.Is(err, core.ErrNoSuchKey) matches any NoSuchKey error.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Code == e.Code && t.Message == "" && t.Err == nil
}

// Wrap returns a copy of e with cause err.
func (e *Error) Wrap(err error) *Error {
	c := *e
	c.Err = err
	return &c
}

// WithResource returns a copy of e naming resource.
func (e *Error) WithResource(resource string) *Error {
	c := *e
	c.Resource = resource
	return &c
}

// Sentinels for errors.Is; they match any error with their code.
var (
	ErrNoSuchBucket       = &Error{Code: CodeNoSuchBucket}
	ErrNoSuchKey          = &Error{Code: CodeNoSuchKey}
	ErrNoSuchUpload       = &Error{Code: CodeNoSuchUpload}
	ErrKeyAlreadyExists   = &Error{Code: CodeKeyAlreadyExists}
	ErrBucketExists       = &Error{Code: CodeBucketAlreadyExists}
	ErrAccessDenied       = &Error{Code: CodeAccessDenied}
	ErrPreconditionFailed = &Error{Code: CodePreconditionFailed}
	ErrLockTimeout        = &Error{Code: CodeLockTimeout}
)

// CodeOf returns the code of the *Error in err's chain, or InternalError.
func CodeOf(err error) Code {
	if e, ok := errors.AsType[*Error](err); ok {
		return e.Code
	}
	return CodeInternalError
}

// HasCode reports whether err's chain holds an *Error with code.
func HasCode(err error, code Code) bool {
	e, ok := errors.AsType[*Error](err)
	return ok && e.Code == code
}

// AsError returns the *Error in err's chain, or an InternalError wrapping
// err.
func AsError(err error) *Error {
	if e, ok := errors.AsType[*Error](err); ok {
		return e
	}
	return InternalError("").Wrap(err)
}

func newErr(code Code, status int, msg string) *Error {
	return &Error{Code: code, Status: status, Message: msg}
}

// BackendError reports an error the storage backend answered with status
// and code: it keeps both, as S3 clients match on the code, and names the
// code as its message. An empty code reports S3Error.
func BackendError(status int, code string) *Error {
	msg := code
	if code == "" {
		code, msg = string(CodeS3Error), "Unknown"
	}
	return newErr(Code(code), status, msg)
}

// NoSuchBucket reports a missing bucket.
func NoSuchBucket(bucket string) *Error {
	return newErr(CodeNoSuchBucket, http.StatusNotFound, "Bucket not found").WithResource(bucket)
}

// NoSuchKey reports a missing object.
func NoSuchKey(key string) *Error {
	return newErr(CodeNoSuchKey, http.StatusNotFound, "Object not found").WithResource(key)
}

// NoSuchUpload reports a missing multipart upload.
func NoSuchUpload(uploadID string) *Error {
	return newErr(CodeNoSuchUpload, http.StatusNotFound, "Upload not found").WithResource(uploadID)
}

// NoSuchLifecycleConfiguration reports a bucket without lifecycle rules.
func NoSuchLifecycleConfiguration(bucket string) *Error {
	return newErr(CodeNoSuchLifecycleConfiguration, http.StatusNotFound, "The lifecycle configuration does not exist").WithResource(bucket)
}

// BucketNotEmpty reports a delete of a bucket that still has objects.
func BucketNotEmpty(bucket string) *Error {
	return newErr(CodeBucketNotEmpty, http.StatusConflict, "The bucket you tried to delete is not empty").WithResource(bucket)
}

// BucketAlreadyOwnedByYou reports an S3 CreateBucket of an existing bucket.
func BucketAlreadyOwnedByYou(bucket string) *Error {
	return newErr(CodeBucketAlreadyOwnedByYou, http.StatusConflict, "The bucket you tried to create already exists, and you own it").WithResource(bucket)
}

// BucketAlreadyExists reports a duplicate bucket.
func BucketAlreadyExists(bucket string) *Error {
	return newErr(CodeBucketAlreadyExists, http.StatusConflict, "The resource already exists").WithResource(bucket)
}

// KeyAlreadyExists reports a create over an existing object.
func KeyAlreadyExists(key string) *Error {
	return newErr(CodeKeyAlreadyExists, http.StatusConflict, "The resource already exists").WithResource(key)
}

// ResourceAlreadyExists reports any other duplicate.
func ResourceAlreadyExists() *Error {
	return newErr(CodeResourceAlreadyExists, http.StatusConflict, "The resource already exists")
}

// InvalidBucketName reports a bucket name outside the naming rules.
func InvalidBucketName(bucket string) *Error {
	return newErr(CodeInvalidBucketName, http.StatusBadRequest, "Bucket name invalid").WithResource(bucket)
}

// InvalidKey reports a key outside the naming rules.
func InvalidKey(key string) *Error {
	return newErr(CodeInvalidKey, http.StatusBadRequest, "Invalid key: "+key).WithResource(key)
}

// InvalidMimeType reports a content type the bucket does not allow.
func InvalidMimeType(mimeType string) *Error {
	return newErr(CodeInvalidMimeType, http.StatusUnsupportedMediaType, "mime type "+mimeType+" is not supported")
}

// InvalidContentType reports a malformed Content-Type header.
func InvalidContentType() *Error {
	return newErr(CodeInvalidMimeType, http.StatusUnsupportedMediaType, "Invalid Content-Type header")
}

// InvalidRange reports an unsatisfiable Range header.
func InvalidRange() *Error {
	return newErr(CodeInvalidRange, http.StatusBadRequest, "invalid range provided")
}

// EntityTooLarge reports an entity above its limit. Empty arguments take
// the defaults "object" and "the maximum allowed size".
func EntityTooLarge(entity, limit string) *Error {
	if entity == "" {
		entity = "object"
	}
	if limit == "" {
		limit = "the maximum allowed size"
	}
	return newErr(CodeEntityTooLarge, http.StatusRequestEntityTooLarge, "The "+entity+" exceeded "+limit)
}

// EntityTooSmall reports an entity below its minimum.
func EntityTooSmall(entity, limit string) *Error {
	if entity == "" {
		entity = "object"
	}
	if limit == "" {
		limit = "the minimum allowed size"
	}
	return newErr(CodeEntityTooSmall, http.StatusBadRequest, "The "+entity+" is smaller than "+limit)
}

// AccessDenied reports a refused authorization; action is optional.
func AccessDenied(action string) *Error {
	if action == "" {
		action = "Access denied"
	}
	return newErr(CodeAccessDenied, http.StatusForbidden, action)
}

// RowLevelSecurity reports a write refused by a row-level security policy.
func RowLevelSecurity() *Error {
	return AccessDenied("new row violates row-level security policy")
}

// ObjectWriteRejected reports an object write that a database trigger
// skipped (RETURN NULL), reverted (RETURN OLD) or redirected to another
// key or version.
func ObjectWriteRejected() *Error {
	return AccessDenied("Object write was rejected by a database trigger")
}

// InvalidJWT reports a token that cannot be verified.
func InvalidJWT(message string) *Error {
	if message == "" {
		message = "Invalid JWT"
	}
	return newErr(CodeInvalidJWT, http.StatusBadRequest, message)
}

// InvalidSignature reports a signed URL token that does not verify.
func InvalidSignature(message string) *Error {
	if message == "" {
		message = "Invalid signature"
	}
	return newErr(CodeInvalidSignature, http.StatusBadRequest, message)
}

// SignatureDoesNotMatch reports an S3 signature mismatch.
func SignatureDoesNotMatch(message string) *Error {
	if message == "" {
		message = "Signature does not match"
	}
	return newErr(CodeSignatureDoesNotMatch, http.StatusForbidden, message)
}

// RequestTimeTooSkewed reports an S3 request outside the clock window.
func RequestTimeTooSkewed() *Error {
	return newErr(CodeRequestTimeTooSkewed, http.StatusForbidden, "The difference between the request time and the server's time is too large.")
}

// ExpiredToken reports an expired token or signed URL.
func ExpiredToken() *Error {
	return newErr(CodeExpiredToken, http.StatusBadRequest, "The provided token has expired.")
}

// InvalidAccessKeyID reports an unknown S3 access key.
func InvalidAccessKeyID() *Error {
	return newErr(CodeInvalidAccessKeyID, http.StatusForbidden, "The Access Key Id you provided does not exist in our records.")
}

// MaximumCredentialsLimit reports a tenant with too many S3 credentials.
func MaximumCredentialsLimit() *Error {
	return newErr(CodeMaximumCredentialsLimit, http.StatusBadRequest, "You have reached the maximum number of credentials allowed")
}

// MissingParameter reports a required parameter that is absent.
func MissingParameter(name string) *Error {
	return newErr(CodeMissingParameter, http.StatusBadRequest, "Missing Required Parameter "+name)
}

// InvalidParameter reports a parameter with an invalid value; message is
// optional.
func InvalidParameter(name, message string) *Error {
	if message == "" {
		message = "Invalid Parameter " + name
	}
	return newErr(CodeInvalidParameter, http.StatusBadRequest, message)
}

// InvalidRequest reports a request that cannot be served as sent.
func InvalidRequest(message string) *Error {
	return newErr(CodeInvalidRequest, http.StatusBadRequest, message)
}

// InvalidArgument reports an invalid S3 argument.
func InvalidArgument(message string) *Error {
	return newErr(CodeInvalidArgument, http.StatusBadRequest, message)
}

// MalformedXML reports an XML body that does not parse or validate.
func MalformedXML(message string) *Error {
	return newErr(CodeMalformedXML, http.StatusBadRequest, message)
}

// IllegalVersioningConfiguration reports an invalid versioning request.
func IllegalVersioningConfiguration(message string) *Error {
	return newErr(CodeIllegalVersioning, http.StatusBadRequest, message)
}

// NoContentProvided reports an upload without a body.
func NoContentProvided() *Error {
	return InvalidRequest("No content provided")
}

// MissingContentLength reports a request that needs Content-Length.
func MissingContentLength() *Error {
	return newErr(CodeMissingContentLength, http.StatusBadRequest, "You must provide the Content-Length HTTP header.")
}

// InvalidUploadID reports an upload ID that does not decode.
func InvalidUploadID(message string) *Error {
	if message == "" {
		message = "Invalid upload id"
	}
	return newErr(CodeInvalidUploadID, http.StatusBadRequest, message)
}

// InvalidUploadSignature reports a multipart upload used by a caller it
// does not belong to.
func InvalidUploadSignature() *Error {
	return newErr(CodeInvalidUploadSignature, http.StatusBadRequest, "Invalid upload Signature")
}

// PreconditionFailed reports a conditional request whose condition failed.
func PreconditionFailed() *Error {
	return newErr(CodePreconditionFailed, http.StatusPreconditionFailed, "At least one of the pre-conditions you specified did not hold")
}

// MissingPart reports a completion that names a part never uploaded.
func MissingPart(part int, uploadID string) *Error {
	return newErr(CodeMissingPart, http.StatusBadRequest, "Part "+strconv.Itoa(part)+" is missing for upload id "+uploadID)
}

// InvalidPart reports a completion whose part entity-tag does not match.
func InvalidPart(part int) *Error {
	return newErr(CodeInvalidPart, http.StatusBadRequest, fmt.Sprintf("One or more of the specified parts could not be found (part %d)", part))
}

// InvalidPartOrder reports completion parts out of order.
func InvalidPartOrder() *Error {
	return newErr(CodeInvalidPartOrder, http.StatusBadRequest, "The list of parts was not in ascending order. Parts must be ordered by part number.")
}

// BadDigest reports a body whose digest or checksum does not match the one
// the client sent.
func BadDigest(message string) *Error {
	return newErr(CodeBadDigest, http.StatusBadRequest, message)
}

// InvalidDigest reports a Content-MD5 that is not a base64 MD5 digest.
func InvalidDigest() *Error {
	return newErr(CodeInvalidDigest, http.StatusBadRequest, "The Content-MD5 you specified is not valid.")
}

// FeatureNotEnabled reports a feature that is off for resource.
func FeatureNotEnabled(resource, feature string) *Error {
	return newErr(CodeFeatureNotEnabled, http.StatusConflict, "The feature "+feature+" is not enabled for this resource").WithResource(resource)
}

// NotSupported reports a feature gstor does not support.
func NotSupported(feature string) *Error {
	return newErr(CodeNotSupported, http.StatusConflict, "The feature "+feature+" is not enabled for this resource")
}

// NotImplemented reports an S3 subresource gstor does not implement.
func NotImplemented(subresource string) *Error {
	return newErr(CodeNotImplemented, http.StatusNotImplemented, "The "+subresource+" subresource is not implemented")
}

// MethodNotAllowed reports an S3 query parameter incompatible with the
// method.
func MethodNotAllowed(parameter string) *Error {
	return newErr(CodeMethodNotAllowed, http.StatusMethodNotAllowed, "The request contains an incompatible query parameter: "+parameter)
}

// VersioningRequiresStandardBucket reports versioning asked of a bucket
// that is not STANDARD.
func VersioningRequiresStandardBucket() *Error {
	return InvalidRequest("Versioning is only supported for Standard buckets")
}

// LifecycleRequiresStandardBucket reports lifecycle rules asked of a
// bucket that is not STANDARD.
func LifecycleRequiresStandardBucket() *Error {
	return InvalidRequest("Versioning and lifecycle are only supported for Standard buckets")
}

// UnableToEmptyBucket reports a bucket too large to empty.
func UnableToEmptyBucket(bucket string) *Error {
	return newErr(CodeInvalidRequest, http.StatusConflict, "Unable to empty the bucket because it contains too many objects").WithResource(bucket)
}

// TenantNotFound reports an unknown or misconfigured tenant.
func TenantNotFound(message string) *Error {
	if message == "" {
		message = "Invalid tenant id"
	}
	return newErr(CodeTenantNotFound, http.StatusBadRequest, message)
}

// DatabaseTimeout reports a statement that hit statement_timeout.
func DatabaseTimeout() *Error {
	return newErr(CodeDatabaseTimeout, http.StatusGatewayTimeout, "The connection to the database timed out")
}

// DatabaseReadOnly reports a database in read-only mode.
func DatabaseReadOnly() *Error {
	return newErr(CodeDatabaseReadOnly, http.StatusServiceUnavailable, "The database is currently in read-only mode. Please try again later.")
}

// DatabaseSchemaMismatch reports a tenant schema older than gstor expects.
func DatabaseSchemaMismatch(where string) *Error {
	return newErr(CodeDatabaseSchemaMismatch, http.StatusServiceUnavailable, "There is a database schema mismatch in a trigger or RLS policy: "+where)
}

// LockTimeout reports a lock that could not be taken in time.
func LockTimeout() *Error {
	return newErr(CodeLockTimeout, http.StatusServiceUnavailable, "acquiring lock timeout")
}

// ResourceLocked reports a resource held by another operation.
func ResourceLocked() *Error {
	return newErr(CodeResourceLocked, http.StatusLocked, "The resource is locked")
}

// SlowDown reports too many requests.
func SlowDown(message string) *Error {
	return newErr(CodeSlowDown, http.StatusTooManyRequests, message)
}

// DatabaseError reports any other database failure.
func DatabaseError(message string) *Error {
	return newErr(CodeDatabaseError, http.StatusInternalServerError, message)
}

// Aborted reports work cancelled before it finished.
func Aborted(message string) *Error {
	return newErr(CodeAborted, http.StatusInternalServerError, message)
}

// InternalError reports an unexpected failure; message is optional.
func InternalError(message string) *Error {
	if message == "" {
		message = "Internal server error"
	}
	return newErr(CodeInternalError, http.StatusInternalServerError, message)
}
