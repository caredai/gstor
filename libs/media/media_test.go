package media

import (
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// source: src/storage/limits.test.ts:198
func TestParseSize(t *testing.T) {
	tests := []struct {
		in   string
		want int64
	}{
		{"1024MB", 1_024_000_000},
		{"2048KB", 2_048_000},
		{"1234B", 1234},
		{"1.5gb", 1_500_000_000},
		{"50mb", 50_000_000},
		{"0.5B", 1},
		{"0.4B", 0},
	}
	for _, tt := range tests {
		got, err := ParseSize(tt.in)
		if err != nil || got != tt.want {
			t.Errorf("ParseSize(%q) = %d, %v, want %d", tt.in, got, err, tt.want)
		}
	}
}

// source: src/storage/limits.test.ts:206
func TestParseSizeTwoDecimals(t *testing.T) {
	units := map[string]int64{"GB": 10_000_000, "MB": 10_000, "KB": 10}
	for h := int64(1); h <= 9999; h++ {
		size := fmt.Sprintf("%d.%02d", h/100, h%100)
		for unit, bytes := range units {
			got, err := ParseSize(size + unit)
			if err != nil || got != h*bytes {
				t.Fatalf("ParseSize(%q) = %d, %v, want %d", size+unit, got, err, h*bytes)
			}
		}
	}
}

// source: src/storage/limits.test.ts:226
func TestParseSizeErrors(t *testing.T) {
	for _, in := range []string{"", "MB", "10", "-1MB", "1.MB", "10TB", "10 MB", "99999999999GB"} {
		if _, err := ParseSize(in); !errors.Is(err, ErrInvalidSize) {
			t.Errorf("ParseSize(%q) error = %v, want ErrInvalidSize", in, err)
		}
	}
}

// source: src/storage/limits.test.ts:93
func TestEffectiveSizeLimit(t *testing.T) {
	ptr := func(v int64) *int64 { return &v }
	const global = 16
	tests := []struct {
		bucket *int64
		want   int64
	}{
		{ptr(0), 0},
		{ptr(8), 8},
		{ptr(global), global},
		{ptr(64), global},
		{nil, global},
	}
	for _, tt := range tests {
		if got := EffectiveSizeLimit(global, tt.bucket); got != tt.want {
			t.Errorf("EffectiveSizeLimit(%d, %v) = %d, want %d", global, tt.bucket, got, tt.want)
		}
	}
}

// source: src/storage/validators/mime-type.test.ts:5
func TestCheckMimeTypeAccepts(t *testing.T) {
	tests := [][2]string{
		{"image/png", "image/png"},
		{"image/png", "image/*"},
		{"Text/Plain;charset=UTF-8", "text/plain"},
		{"text/plain", "TEXT/PLAIN"},
		{"Image/PNG", "IMAGE/*"},
		{"text/plain;charset=UTF-8", "text/plain"},
		{"application/json; charset=utf-8", "application/json"},
		{"text/plain;charset=UTF-8", "text/*"},
		{"text/plain", "text/plain;charset=UTF-8"},
		{"Text/Plain;charset=iso-8859-1", "TEXT/PLAIN;charset=UTF-8"},
		{"text/plain; charset=UTF-8", "\tTEXT/*; note=\"a,b;c\"\t"},
		{"application/vnd.example_type+json; x!#$%&'*+.^_`|~=value", "application/vnd.example_type+json"},
		{"\tText/Plain\t; charset=\"UTF-8\"; note=\"a,b;c/d\\\"e\\\\f\"\t", "text/plain"},
		{"text/plain;; charset=UTF-8;", "text/*"},
		{"text/plain; note=\"caf\xe9\"", "text/plain"},
	}
	for _, tt := range tests {
		if err := CheckMimeType(tt[0], []string{tt[1]}); err != nil {
			t.Errorf("CheckMimeType(%q, [%q]) = %v, want nil", tt[0], tt[1], err)
		}
	}
}

// source: src/storage/validators/mime-type.test.ts:27
func TestCheckMimeTypeSkipsMalformedRules(t *testing.T) {
	invalid := []string{"garbage*", "*/*", "*/png", "image/p*", "image/png/extra"}
	if err := CheckMimeType("image/png", invalid); !errors.Is(err, ErrInvalidMimeType) {
		t.Errorf("CheckMimeType with only malformed rules = %v, want ErrInvalidMimeType", err)
	}
	if err := CheckMimeType("image/png", append(slices.Clone(invalid), "image/png")); err != nil {
		t.Errorf("CheckMimeType with a valid rule = %v, want nil", err)
	}
	for _, rule := range []string{
		"text/plain;foo",
		"text/plain;foo=x, application/pdf",
		"text/plain;note=\"unterminated",
		"text/*;note=\"ok\"junk",
		"text/plain;note=\"ğ\"",
		"\rtext/plain",
		"text/plain\n",
		" text/plain",
	} {
		if err := CheckMimeType("text/plain", []string{rule}); !errors.Is(err, ErrInvalidMimeType) {
			t.Errorf("CheckMimeType(text/plain, [%q]) = %v, want ErrInvalidMimeType", rule, err)
		}
		if err := CheckMimeType("text/plain", []string{rule, "text/plain"}); err != nil {
			t.Errorf("CheckMimeType(text/plain, [%q, text/plain]) = %v, want nil", rule, err)
		}
	}
}

// source: src/storage/validators/mime-type.test.ts:55
func TestCheckMimeTypeRejects(t *testing.T) {
	if err := CheckMimeType("image/png;foo=bar", []string{"image/jpeg"}); !errors.Is(err, ErrInvalidMimeType) {
		t.Errorf("not allowed: %v", err)
	}
	if err := CheckMimeType("notamediatype", []string{"text/plain"}); !errors.Is(err, ErrInvalidMimeType) {
		t.Errorf("malformed: %v", err)
	}
	for _, v := range []string{
		"image/png/extra",
		"image/png;foo=x, application/pdf",
		"image/png;foo",
		"image/png;foo=\"unterminated",
		"image/png;foo=\"ok\"junk",
		"image/png;foo=bar baz",
		"image/png;foo=\"bad\x00value\"",
		"image/png;foo=\"bad\x7fvalue\"",
		"image/png\n",
		"image/png;\r\nfoo=bar",
		"image/",
		"image/*",
	} {
		if err := CheckMimeType(v, []string{"image/*"}); !errors.Is(err, ErrInvalidMimeType) {
			t.Errorf("CheckMimeType(%q, [image/*]) = %v, want ErrInvalidMimeType", v, err)
		}
	}
}

func TestNormalizeAllowedMimeTypes(t *testing.T) {
	got, err := NormalizeAllowedMimeTypes([]string{"Image/*", "text/plain; charset=utf-8", "TEXT/PLAIN", "application/pdf"})
	want := []string{"image/*", "text/plain", "application/pdf"}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("NormalizeAllowedMimeTypes = %q, %v, want %q", got, err, want)
	}
	for _, bad := range []string{"*/*", "image", "image/png/x", "text/" + strings.Repeat("a", MaxAllowedMimeTypeLength)} {
		if _, err := NormalizeAllowedMimeTypes([]string{bad}); !errors.Is(err, ErrInvalidMimeType) {
			t.Errorf("NormalizeAllowedMimeTypes([%.20q]) = %v, want ErrInvalidMimeType", bad, err)
		}
	}
}

// source: src/storage/validators/content-encoding.test.ts
func TestNormalizeContentEncoding(t *testing.T) {
	tests := []struct{ in, want string }{
		{" gzip, br ", "gzip, br"},
		{"", ""},
		{"gzip, ", "gzip"},
		{", gzip,,br,", "gzip, br"},
		{" , \t, ", ""},
		{", aws-chunked,,identity,", ""},
		{"identity, GZIP, Identity, br", "GZIP, br"},
		{"GZIP, AWS-CHUNKED, br", "GZIP, br"},
	}
	for _, tt := range tests {
		got, err := NormalizeContentEncoding(tt.in)
		if err != nil || got != tt.want {
			t.Errorf("NormalizeContentEncoding(%q) = %q, %v, want %q", tt.in, got, err, tt.want)
		}
	}
	for _, bad := range []string{"gzip\r\nX-Foo: bar", "gzip;", "gzip br", "gzip, br", strings.Repeat("g", 8193)} {
		if _, err := NormalizeContentEncoding(bad); !errors.Is(err, ErrInvalidContentEncoding) {
			t.Errorf("NormalizeContentEncoding(%.20q) error = %v, want ErrInvalidContentEncoding", bad, err)
		}
	}
}

func TestDecodeUserMetadata(t *testing.T) {
	enc := base64.StdEncoding.EncodeToString([]byte(`{"a":"b"}`))
	if got, ok := DecodeUserMetadata(enc); !ok || string(got) != `{"a":"b"}` {
		t.Errorf("DecodeUserMetadata(%q) = %s, %v", enc, got, ok)
	}
	raw := base64.RawURLEncoding.EncodeToString([]byte(`{"k":"??>"}`))
	if got, ok := DecodeUserMetadata(raw); !ok || string(got) != `{"k":"??>"}` {
		t.Errorf("DecodeUserMetadata(%q) = %s, %v", raw, got, ok)
	}
	for _, bad := range []string{"%%%", base64.StdEncoding.EncodeToString([]byte("not json"))} {
		if _, ok := DecodeUserMetadata(bad); ok {
			t.Errorf("DecodeUserMetadata(%q) ok, want failure", bad)
		}
	}
}

// source: src/storage/validators/x-robots-tag.test.ts
func TestCheckXRobotsTag(t *testing.T) {
	valid := []string{
		"all", "noindex", "nofollow", "none", "nosnippet", "indexifembedded", "notranslate", "noimageindex",
		"noindex, nofollow",
		"noindex,   nofollow,  noimageindex",
		"noindex, nofollow,   ",
		"noindex,",
		"max-snippet: 50", "max-snippet: 0", "max-snippet: -1",
		"max-video-preview: 50", "max-video-preview: 0", "max-video-preview: -1",
		"max-image-preview: none", "max-image-preview: standard", "max-image-preview: large",
		"unavailable_after: Wed, 03 Dec 2025 13:09:53 GMT",
		"unavailable_after: 2025-12-03T13:09:53Z",
		"unavailable_after: 2025-12-03",
		"unavailable_after: Wed, 03 Dec 2025 13:09:53 GMT, noindex",
		"unavailable_after:  Wed, 03 Dec 2025 13:09:53 GMT, noindex",
		"googlebot: noindex",
		"googlebot: noindex, nofollow",
		"BadBot: noindex, nofollow, googlebot: nofollow",
		"noindex, max-snippet: 100",
		"googlebot: noindex, max-snippet: 50",
		"noindex, nofollow, max-snippet: 100, max-image-preview: large",
		"max-snippet:    50",
		"  noindex, nofollow  ",
	}
	for _, v := range valid {
		if err := CheckXRobotsTag(v); err != nil {
			t.Errorf("CheckXRobotsTag(%q) = %v, want nil", v, err)
		}
	}

	invalid := []struct{ in, msg string }{
		{"", "X-Robots-Tag header value must be a non-empty string"},
		{"   ", "X-Robots-Tag header value must be a non-empty string"},
		{"noindex,  , nofollow", "X-Robots-Tag header contains empty rule"},
		{"invalidrule", `Invalid X-Robots-Tag rule: "invalidrule"`},
		{"noindex, invalidrule, nofollow", `Invalid X-Robots-Tag rule: "invalidrule"`},
		{"max-image-preview: invalid", `X-Robots-Tag "max-image-preview" value must be one of: none, standard, large`},
		{"max-image-preview:", `X-Robots-Tag rule "max-image-preview" requires a value`},
		{"unavailable_after: not-a-date", `X-Robots-Tag "unavailable_after" value must be a valid date`},
		{"unavailable_after:", `X-Robots-Tag rule "unavailable_after" requires a value`},
		{"googlebot:", `X-Robots-Tag user agent "googlebot" has no rules specified`},
		{"googlebot:   ", `X-Robots-Tag user agent "googlebot" has no rules specified`},
		{"googlebot: invalidrule", `Invalid X-Robots-Tag rule: "invalidrule"`},
		{"unknown-rule: invalidvalue", `Invalid X-Robots-Tag rule: "invalidvalue"`},
		{"no index", `Invalid X-Robots-Tag rule: "no index"`},
	}
	for _, rule := range []string{"max-snippet", "max-video-preview"} {
		for _, v := range []string{"-2", "abc", "-0.5", "-1.5", "50a", "0x10", "1e3"} {
			invalid = append(invalid, struct{ in, msg string }{
				rule + ": " + v, fmt.Sprintf("X-Robots-Tag %q value must be an integer >= -1", rule),
			})
		}
		for _, v := range []string{"", "   "} {
			invalid = append(invalid, struct{ in, msg string }{
				rule + ": " + v, fmt.Sprintf("X-Robots-Tag rule %q requires a value", rule),
			})
		}
	}
	for _, tt := range invalid {
		err := CheckXRobotsTag(tt.in)
		if !errors.Is(err, ErrInvalidXRobotsTag) || !strings.Contains(err.Error(), tt.msg) {
			t.Errorf("CheckXRobotsTag(%q) = %v, want error containing %q", tt.in, err, tt.msg)
		}
	}
}

// source: src/test/object.test.ts:1004
// source: src/test/object.test.ts:1029
func TestValidMediaType(t *testing.T) {
	for in, want := range map[string]bool{
		"image/png":                       true,
		"text/plain; charset=utf-8":       true,
		"multipart/form-data; boundary=x": true,
		"thisisnotarealmimetype":          false,
		"image/\tjpg":                     false,
		"/png":                            false,
	} {
		if got := ValidMediaType(in); got != want {
			t.Errorf("ValidMediaType(%q) = %v, want = %v", in, got, want)
		}
	}
}
