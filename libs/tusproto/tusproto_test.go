package tusproto

import (
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/caredai/gstor/libs/naming"
)

// source: src/storage/protocols/tus/upload-id.test.ts:16 (path separator form)
func TestUploadIDRoundTrip(t *testing.T) {
	for _, key := range []string{"cat.png", "folder/cat.png", "folder/sub/cat.png", "report-$v-2026.txt", "folder-$v-one/report.txt"} {
		id := UploadID{Tenant: "tenant", Bucket: "bucket", Key: key, Version: "version-id"}
		want := "tenant/bucket/" + key + "/version-id"
		if got := id.String(); got != want {
			t.Errorf("String() = %q, want = %q", got, want)
		}
		got, err := ParseUploadID(want)
		if err != nil || got != id {
			t.Errorf("ParseUploadID(%q) = %+v, %v, want = %+v", want, got, err, id)
		}
		back, err := ParseURLID("tenant", id.URLID())
		if err != nil || back != id {
			t.Errorf("ParseURLID(URLID) = %+v, %v, want = %+v", back, err, id)
		}
	}
}

func TestParseUploadIDErrors(t *testing.T) {
	tests := []struct {
		in   string
		want error
	}{
		{"tenant/bucket", ErrInvalidUploadID},
		{"tenant/bucket/key/", ErrMissingVersion},
		{"tenant/bucket/", ErrMissingVersion},
		{"tenant/bucket/v", naming.ErrInvalidKey},
		{"/bucket/key/v", ErrMissingTenant},
		{"tenant/bad#bucket/key/v", naming.ErrInvalidBucketName},
	}
	for _, tt := range tests {
		if _, err := ParseUploadID(tt.in); !errors.Is(err, tt.want) {
			t.Errorf("ParseUploadID(%q) = %v, want = %v", tt.in, err, tt.want)
		}
	}
	if _, err := ParseURLID("tenant", "!!"); !errors.Is(err, ErrInvalidUploadID) {
		t.Errorf("ParseURLID(!!) = %v", err)
	}
	// Padded base64url still decodes.
	if id, err := ParseURLID("t", "Yi9rL3Y="); err != nil || id.Key != "k" {
		t.Errorf("ParseURLID(padded) = %+v, %v", id, err)
	}
}

func TestURLSegment(t *testing.T) {
	tests := []struct {
		path string
		seg  string
		ok   bool
	}{
		{"/upload/resumable", "", false},
		{"/upload/resumable/", "", false},
		{"/upload/resumable/sign", "", false},
		{"/upload/resumable/YWJj", "YWJj", true},
		{"/upload/resumable/sign/YWJj/", "YWJj", true},
	}
	for _, tt := range tests {
		seg, ok := URLSegment(tt.path, "/upload/resumable/sign")
		if seg != tt.seg || ok != tt.ok {
			t.Errorf("URLSegment(%q) = %q, %v, want = %q, %v", tt.path, seg, ok, tt.seg, tt.ok)
		}
	}
}

func TestParseMetadata(t *testing.T) {
	got, err := ParseMetadata("bucketName YnVja2V0,objectName Y2F0LnBuZw==,is_confidential,empty ")
	want := Metadata{"bucketName": "bucket", "objectName": "cat.png", "is_confidential": "", "empty": ""}
	if err != nil || !maps.Equal(got, want) {
		t.Errorf("ParseMetadata = %v, %v, want = %v", got, err, want)
	}
	for _, bad := range []string{"", "  ", "key", "a YQ==,a YQ==", "a YQ", "a Y*==", "a b c", ",a", "kéy YQ==", "a  YQ=="} {
		if bad == "key" {
			continue
		}
		if _, err := ParseMetadata(bad); !errors.Is(err, ErrInvalidMetadata) {
			t.Errorf("ParseMetadata(%q) = %v, want = ErrInvalidMetadata", bad, err)
		}
	}
	m := Metadata{"objectName": "a/b.png", "flag": ""}
	if s := m.String(); s != "flag,objectName YS9iLnBuZw==" {
		t.Errorf("String() = %q", s)
	}
	if back, err := ParseMetadata(m.String()); err != nil || !maps.Equal(back, m) {
		t.Errorf("round trip = %v, %v", back, err)
	}
}

func TestUserMetadata(t *testing.T) {
	if got := (Metadata{MetaMetadata: `{"a":"b"}`}).UserMetadata(); got["a"] != "b" {
		t.Errorf("UserMetadata = %v", got)
	}
	for _, raw := range []string{"", "not json", "[1]"} {
		if got := (Metadata{MetaMetadata: raw}).UserMetadata(); got != nil {
			t.Errorf("UserMetadata(%q) = %v, want nil", raw, got)
		}
	}
}

// source: src/http/routes/tus/lifecycle.ts:285
func TestCacheControl(t *testing.T) {
	for in, want := range map[string]string{"3600": "max-age=3600", "-1": "max-age=-1", "": "no-cache", "-": "no-cache", "max-age=1": "no-cache", "1.5": "no-cache"} {
		if got := CacheControl(in); got != want {
			t.Errorf("CacheControl(%q) = %q, want = %q", in, got, want)
		}
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"0": 0, "42": 42, "9223372036854775807": 1<<63 - 1} {
		if got, ok := ParseSize(in); !ok || got != want {
			t.Errorf("ParseSize(%q) = %d, %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "-1", "+1", " 1", "1.0", "9223372036854775808", "abc"} {
		if _, ok := ParseSize(in); ok {
			t.Errorf("ParseSize(%q) succeeded", in)
		}
	}
	if got := FormatExpires(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)); got != "Fri, 02 Jan 2026 03:04:05 GMT" {
		t.Errorf("FormatExpires = %q", got)
	}
	if ErrNotFound.Error() != "The file for this url was not found" {
		t.Errorf("Error() = %q", ErrNotFound.Error())
	}
}
