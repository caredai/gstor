package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestErrorIs(t *testing.T) {
	err := fmt.Errorf("find: %w", NoSuchKey("a/b"))
	if !errors.Is(err, ErrNoSuchKey) {
		t.Errorf("errors.Is(NoSuchKey, ErrNoSuchKey) = false, want = true")
	}
	if errors.Is(err, ErrNoSuchBucket) {
		t.Errorf("errors.Is(NoSuchKey, ErrNoSuchBucket) = true, want = false")
	}
	if got := CodeOf(err); got != CodeNoSuchKey {
		t.Errorf("CodeOf() = %s, want = %s", got, CodeNoSuchKey)
	}
	if got := CodeOf(errors.New("x")); got != CodeInternalError {
		t.Errorf("CodeOf(plain) = %s, want = %s", got, CodeInternalError)
	}
	cause := errors.New("boom")
	wrapped := InternalError("").Wrap(cause)
	if !errors.Is(wrapped, cause) {
		t.Errorf("errors.Is(wrapped, cause) = false, want = true")
	}
	if got := AsError(cause); got.Status != http.StatusInternalServerError || !errors.Is(got, cause) {
		t.Errorf("AsError(plain) = %+v, want = InternalError wrapping cause", got)
	}
}

func TestErrorCatalog(t *testing.T) {
	tests := []struct {
		err    *Error
		code   Code
		status int
		msg    string
	}{
		{NoSuchBucket("b"), CodeNoSuchBucket, 404, "Bucket not found"},
		{NoSuchKey("k"), CodeNoSuchKey, 404, "Object not found"},
		{NoSuchUpload("u"), CodeNoSuchUpload, 404, "Upload not found"},
		{BucketNotEmpty("b"), CodeBucketNotEmpty, 409, "The bucket you tried to delete is not empty"},
		{KeyAlreadyExists("k"), CodeKeyAlreadyExists, 409, "The resource already exists"},
		{InvalidKey("a\x00"), CodeInvalidKey, 400, "Invalid key: a\x00"},
		{InvalidMimeType("text/x"), CodeInvalidMimeType, 415, "mime type text/x is not supported"},
		{EntityTooLarge("", ""), CodeEntityTooLarge, 413, "The object exceeded the maximum allowed size"},
		{EntityTooLarge("user_metadata", ""), CodeEntityTooLarge, 413, "The user_metadata exceeded the maximum allowed size"},
		{MissingParameter("key"), CodeMissingParameter, 400, "Missing Required Parameter key"},
		{NotSupported("x"), CodeNotSupported, 409, "The feature x is not enabled for this resource"},
		{NotImplemented("acl"), CodeNotImplemented, 501, "The acl subresource is not implemented"},
		{VersioningRequiresStandardBucket(), CodeInvalidRequest, 400, "Versioning is only supported for Standard buckets"},
		{UnableToEmptyBucket("b"), CodeInvalidRequest, 409, "Unable to empty the bucket because it contains too many objects"},
		{DatabaseTimeout(), CodeDatabaseTimeout, 504, "The connection to the database timed out"},
		{PreconditionFailed(), CodePreconditionFailed, 412, "At least one of the pre-conditions you specified did not hold"},
		{InvalidAccessKeyID(), CodeInvalidAccessKeyID, 403, "The Access Key Id you provided does not exist in our records."},
	}
	for _, tt := range tests {
		if tt.err.Code != tt.code || tt.err.Status != tt.status || tt.err.Message != tt.msg {
			t.Errorf("got = %s %d %q, want = %s %d %q", tt.err.Code, tt.err.Status, tt.err.Message, tt.code, tt.status, tt.msg)
		}
	}
}

func TestPrincipalFromClaims(t *testing.T) {
	tests := []struct {
		claims string
		role   string
		ok     bool
	}{
		{`{"sub":"u1"}`, RoleAnon, true},
		{`{"role":"authenticated","sub":"u1"}`, RoleAuthenticated, true},
		{`{"role":"service_role"}`, RoleService, true},
		{`{"role":"postgres"}`, "", false},
		{`{"role":"pg_read_all_data"}`, "", false},
		{`{"role":"none"}`, "", false},
		{`{"role":"a; drop"}`, "", false},
		{`{"role":"Admin"}`, "", false},
		{`[]`, "", false},
	}
	for _, tt := range tests {
		p, err := PrincipalFromClaims(json.RawMessage(tt.claims))
		if (err == nil) != tt.ok || p.Role != tt.role {
			t.Errorf("PrincipalFromClaims(%s) = %q, %v, want = %q, ok %v", tt.claims, p.Role, err, tt.role, tt.ok)
		}
	}
}

func TestVersioningAndBucketUpdate(t *testing.T) {
	if VersioningDisabled.Versioned() || !VersioningSuspended.Versioned() {
		t.Errorf("Versioned() wrong")
	}
	if !(BucketUpdate{}).Empty() {
		t.Errorf("BucketUpdate{}.Empty() = false, want = true")
	}
	if (BucketUpdate{ClearFileSizeLimit: true}).Empty() {
		t.Errorf("BucketUpdate{Clear}.Empty() = true, want = false")
	}
}

func TestNewUUID(t *testing.T) {
	a, b := NewUUID(), NewUUID()
	if len(a) != 36 || a[14] != '7' || a == b || !strings.ContainsAny(a[19:20], "89ab") {
		t.Errorf("NewUUID() = %q, %q, want = distinct v7 UUIDs", a, b)
	}
}
