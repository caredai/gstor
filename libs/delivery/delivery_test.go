package delivery

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// source: src/storage/range.test.ts:6
func TestParseRange(t *testing.T) {
	tests := []struct {
		in   string
		want ByteRange
	}{
		{"bytes=0-0", ByteRange{0, 0}},
		{"bytes=2-5", ByteRange{2, 5}},
		{"Bytes=2-5", ByteRange{2, 5}},
		{"BYTES=7-", ByteRange{7, 9}},
		{"bYtEs=-5", ByteRange{5, 9}},
		{"bytes=7-", ByteRange{7, 9}},
		{"bytes=-5", ByteRange{5, 9}},
		{"bytes=8-99", ByteRange{8, 9}},
		{"bytes=9-9", ByteRange{9, 9}},
		{"bytes=0-9", ByteRange{0, 9}},
		{"bytes=-99", ByteRange{0, 9}},
	}
	for _, tt := range tests {
		got, err := ParseRange(tt.in, 10)
		if err != nil || got != tt.want {
			t.Errorf("ParseRange(%q) = %v, %v, want = %v", tt.in, got, err, tt.want)
		}
	}
	// source: src/storage/range.test.ts:24
	for _, in := range []string{"bytes=-0", "BYTES=10-12", "bytes=8-4", "bytes=-", "BYTES=a-b", "ITEMS=0-1", "bytes=0-1,3-4", "bytes=0-9007199254740992"} {
		if _, err := ParseRange(in, 10); !errors.Is(err, ErrInvalidRange) {
			t.Errorf("ParseRange(%q) error = %v, want = ErrInvalidRange", in, err)
		}
	}
	if _, err := ParseRange("bytes=0-0", 0); !errors.Is(err, ErrInvalidRange) {
		t.Errorf("ParseRange of an empty object = %v, want = ErrInvalidRange", err)
	}
	if got, want := (ByteRange{2, 5}).ContentRange(10), "bytes 2-5/10"; got != want {
		t.Errorf("ContentRange = %q, want = %q", got, want)
	}
	if got := (ByteRange{2, 5}).Length(); got != 4 {
		t.Errorf("Length = %d, want = 4", got)
	}
}

// source: src/storage/range.test.ts:33
func TestParseCopySourceRange(t *testing.T) {
	for in, want := range map[string]ByteRange{
		"bytes=0-0": {0, 0}, "bytes=2-5": {2, 5}, "bytes=9-9": {9, 9}, "bytes=0-9": {0, 9},
	} {
		if got, err := ParseCopySourceRange(in, 10); err != nil || got != want {
			t.Errorf("ParseCopySourceRange(%q) = %v, %v, want = %v", in, got, err, want)
		}
	}
	for _, in := range []string{"bytes=-5", "bytes=7-", "bytes=10-12", "bytes=8-4", "bytes=a-b", "items=0-1", "Bytes=0-1"} {
		if _, err := ParseCopySourceRange(in, 10); !errors.Is(err, ErrInvalidRange) {
			t.Errorf("ParseCopySourceRange(%q) error = %v, want = ErrInvalidRange", in, err)
		}
	}
}

// source: src/internal/http/conditional.test.ts:5
func TestParseHTTPDate(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	tests := map[string]string{
		"Sun, 06 Nov 1994 08:49:37 GMT":     "1994-11-06T08:49:37Z",
		"Sat, 31 Dec 2016 23:59:60 GMT":     "2016-12-31T23:59:59Z",
		"Sunday, 06-Nov-94 08:49:37 GMT":    "1994-11-06T08:49:37Z",
		"Sunday, 06-Nov-26 08:49:37 GMT":    "2026-11-06T08:49:37Z",
		"Wednesday, 01-Jan-70 00:00:00 GMT": "2070-01-01T00:00:00Z",
		"Monday, 01-Jun-76 00:00:00 GMT":    "2076-06-01T00:00:00Z",
		"Monday, 01-Jun-76 00:00:01 GMT":    "1976-06-01T00:00:01Z",
		"Friday, 31-Dec-76 00:00:00 GMT":    "1976-12-31T00:00:00Z",
		"Sun Nov  6 08:49:37 1994":          "1994-11-06T08:49:37Z",
		"Sun Nov 16 08:49:37 1994":          "1994-11-16T08:49:37Z",
		"  Sun, 06 Nov 1994 08:49:37 GMT ":  "1994-11-06T08:49:37Z",
	}
	for in, want := range tests {
		got, ok := ParseHTTPDate(in, now)
		if !ok || got.Format(time.RFC3339) != want {
			t.Errorf("ParseHTTPDate(%q) = %v, %v, want = %s", in, got, ok, want)
		}
	}
	// source: src/internal/http/conditional.test.ts:23
	for _, in := range []string{
		"0", "12345", "2022-10-01T00:00:00.000Z", "not-a-date", "",
		"Sun, 31 Feb 1994 08:49:37 GMT", "Sun, 06 Nov 1994 25:00:00 GMT",
		"Sun, 06 Nov 1994 08:49:61 GMT", "Sun, 06 Nov 1994 08:49:37 UTC",
		"Sun, 06 Nov 0050 08:49:37 GMT",
	} {
		if got, ok := ParseHTTPDate(in, now); ok {
			t.Errorf("ParseHTTPDate(%q) = %v, want = invalid", in, got)
		}
	}
}

// source: src/internal/http/conditional.test.ts:55
func TestUnquoteETag(t *testing.T) {
	tests := map[string]string{
		`"abc"`: "abc", `W/"abc"`: "abc", `  W/"abc"  `: "abc", "abc": "abc",
		`""`: "", `W/""`: "", `w/"abc"`: `w/"abc"`, `W/ "abc"`: ` "abc"`,
	}
	for in, want := range tests {
		if got := UnquoteETag(in); got != want {
			t.Errorf("UnquoteETag(%q) = %q, want = %q", in, got, want)
		}
	}
}

// source: src/internal/http/conditional.test.ts:70
func TestMatchETag(t *testing.T) {
	type pair struct{ cond, etag string }
	check := func(name string, opts MatchOptions, want bool, pairs []pair) {
		t.Helper()
		for _, p := range pairs {
			if got := MatchETag(p.cond, p.etag, opts); got != want {
				t.Errorf("%s: MatchETag(%q, %q) = %v, want = %v", name, p.cond, p.etag, got, want)
			}
		}
	}
	check("weak", MatchOptions{}, true, []pair{
		{`"abc"`, `"abc"`},
		{`W/"abc"`, `"abc"`},
		{`"abc"`, `W/"abc"`},
		{`W/"abc"`, `W/"abc"`},
		{`abc`, `W/"abc"`},
		{`"old", W/"abc", "other"`, `W/"abc"`},
		{`"a,b"`, `W/"a,b"`},
		{`"x,*,y", "a,b"`, `"a,b"`},
		{`*`, `W/"abc"`},
		{` * `, `"abc"`},
		{`""`, `""`},
		{`"old", ""`, `""`},
	})
	// source: src/internal/http/conditional.test.ts:86
	check("weak", MatchOptions{}, false, []pair{
		{`"other"`, `"abc"`},
		{`w/"abc"`, `"abc"`},
		{`W/ "abc"`, `"abc"`},
		{`"stale,*,etag"`, `"abc"`},
		{`*, "other"`, `"abc"`},
		{`"other", *`, `W/"abc"`},
		{`*, "other"`, `"*"`},
		{``, `"abc"`},
		{`   `, `""`},
		{`"foo", `, `""`},
		{`, ,`, `""`},
		{``, `""`},
	})
	strong := MatchOptions{Comparison: Strong}
	// source: src/internal/http/conditional.test.ts:103
	check("strong", strong, true, []pair{
		{`"abc"`, `"abc"`},
		{`abc`, `"abc"`},
		{`"old", "abc", "other"`, `"abc"`},
		{`W/"abc", "abc"`, `"abc"`},
		{`"a,b"`, `"a,b"`},
		{`""`, `""`},
		{`*`, `"abc"`},
		{` * `, `W/"abc"`},
	})
	// source: src/internal/http/conditional.test.ts:116
	check("strong", strong, false, []pair{
		{`W/"abc"`, `"abc"`},
		{`W/abc`, `"abc"`},
		{`"old", W/"abc"`, `"abc"`},
		{`"abc"`, `W/"abc"`},
		{`W/"abc"`, `W/"abc"`},
		{`W/""`, `""`},
		{`""`, `W/""`},
		{`*, "other"`, `"abc"`},
		{`*, "other"`, `W/"abc"`},
		{``, `"abc"`},
	})
	// source: src/internal/http/conditional.test.ts:131
	check("no wildcard", MatchOptions{NoWildcard: true}, false, []pair{{`*`, `W/"abc"`}, {`*`, `"*"`}})
	check("no wildcard", MatchOptions{NoWildcard: true, Comparison: Strong}, false, []pair{{`*`, `"abc"`}, {`*`, `"*"`}})
	check("no wildcard", MatchOptions{NoWildcard: true, Comparison: Strong}, true, []pair{{`"*"`, `"*"`}})
	check("no wildcard", MatchOptions{NoWildcard: true}, true, []pair{{`*, W/"abc"`, `W/"abc"`}})
}

func TestEvaluateRead(t *testing.T) {
	const etag = `"e1"`
	modified := time.Date(2026, 1, 1, 12, 0, 0, 500e6, time.UTC)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	old := "Sat, 01 Jan 2000 00:00:00 GMT"
	same := "Thu, 01 Jan 2026 12:00:00 GMT"
	tests := []struct {
		name    string
		headers map[string]string
		want    Outcome
	}{
		{"none", nil, Proceed},
		// source: src/storage/renderer/renderer.test.ts:184
		{"stale If-Match beats a matching If-None-Match", map[string]string{"If-Match": `"stale"`, "If-None-Match": etag}, PreconditionFailed},
		{"old If-Unmodified-Since", map[string]string{"If-Unmodified-Since": old, "If-None-Match": etag}, PreconditionFailed},
		// source: src/storage/renderer/renderer.test.ts:200
		{"weak If-Match", map[string]string{"If-Match": "W/" + etag}, PreconditionFailed},
		// source: src/storage/renderer/renderer.test.ts:215
		{"weak If-None-Match", map[string]string{"If-None-Match": "W/" + etag}, NotModified},
		// source: src/storage/renderer/renderer.test.ts:241
		{"If-Match overrides If-Unmodified-Since", map[string]string{"If-Match": etag, "If-Unmodified-Since": old}, Proceed},
		// source: src/storage/renderer/renderer.test.ts:259
		{"If-None-Match revalidation", map[string]string{"If-None-Match": etag}, NotModified},
		{"If-None-Match wildcard", map[string]string{"If-None-Match": "*"}, NotModified},
		{"If-None-Match miss ignores If-Modified-Since", map[string]string{"If-None-Match": `"x"`, "If-Modified-Since": same}, Proceed},
		{"empty If-None-Match", map[string]string{"If-None-Match": "", "If-Modified-Since": same}, Proceed},
		{"If-Modified-Since equal", map[string]string{"If-Modified-Since": same}, NotModified},
		{"If-Modified-Since older", map[string]string{"If-Modified-Since": old}, Proceed},
		{"invalid If-Modified-Since", map[string]string{"If-Modified-Since": "yesterday"}, Proceed},
		{"If-Unmodified-Since equal", map[string]string{"If-Unmodified-Since": same}, Proceed},
	}
	for _, tt := range tests {
		h := http.Header{}
		for k, v := range tt.headers {
			h.Set(k, v)
		}
		if got := PreconditionsFrom(h, now).EvaluateRead(etag, modified); got != tt.want {
			t.Errorf("%s: EvaluateRead = %v, want = %v", tt.name, got, tt.want)
		}
	}
}

func TestEvaluateCopySource(t *testing.T) {
	const etag = `"e1"`
	modified := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	before, after := modified.Add(-time.Hour), modified.Add(time.Hour)
	s := func(v string) *string { return &v }
	tests := []struct {
		p    Preconditions
		want Outcome
	}{
		{Preconditions{}, Proceed},
		{Preconditions{IfMatch: s(etag)}, Proceed},
		{Preconditions{IfMatch: s(`"x"`)}, PreconditionFailed},
		{Preconditions{IfMatch: s(etag), IfUnmodifiedSince: &before}, Proceed},
		{Preconditions{IfUnmodifiedSince: &before}, PreconditionFailed},
		{Preconditions{IfNoneMatch: s(etag)}, PreconditionFailed},
		{Preconditions{IfNoneMatch: s(`"x"`), IfModifiedSince: &after}, Proceed},
		{Preconditions{IfModifiedSince: &after}, PreconditionFailed},
		{Preconditions{IfModifiedSince: &before}, Proceed},
	}
	for i, tt := range tests {
		if got := tt.p.EvaluateCopySource(etag, modified); got != tt.want {
			t.Errorf("case %d: EvaluateCopySource = %v, want = %v", i, got, tt.want)
		}
	}
}

// source: src/storage/renderer/cache-control.test.ts:3
func TestHasDirective(t *testing.T) {
	if !HasDirective("public, max-age=3600, NO-TRANSFORM", "no-transform") {
		t.Error("HasDirective missed a case-insensitive directive")
	}
	if HasDirective(`private="X-Foo, no-transform, X-Bar", max-age=3600`, "no-transform") {
		t.Error("HasDirective matched a quoted value")
	}
}

// source: src/storage/renderer/cache-control.test.ts:17
func TestMergeDirectives(t *testing.T) {
	tests := []struct {
		base, additions, want []string
	}{
		{[]string{"public, max-age=3600"}, []string{"stale-while-revalidate=120"}, []string{"public, max-age=3600", "stale-while-revalidate=120"}},
		{[]string{"no-cache"}, []string{"stale-while-revalidate=120"}, []string{"no-cache", "stale-while-revalidate=120"}},
		{[]string{"public, max-age=3600", "stale-while-revalidate=30"}, []string{"stale-while-revalidate=120"}, []string{"public, max-age=3600", "stale-while-revalidate=30"}},
		{[]string{"public, max-age=3600, stale-while-revalidate=999"}, []string{"stale-while-revalidate=120", "stale-if-error=300"}, []string{"public, max-age=3600, stale-while-revalidate=999", "stale-if-error=300"}},
		{[]string{"Public, Max-Age=3600"}, []string{"max-age=60", "no-store"}, []string{"Public, Max-Age=3600", "no-store"}},
		{[]string{`private="Set-Cookie, X-Foo", stale-while-revalidate=999`}, []string{"stale-while-revalidate=120", "stale-if-error=300"}, []string{`private="Set-Cookie, X-Foo", stale-while-revalidate=999`, "stale-if-error=300"}},
		{[]string{`private="a \"quoted\" value", stale-while-revalidate=999`}, []string{"stale-while-revalidate=120"}, []string{`private="a \"quoted\" value", stale-while-revalidate=999`}},
		{[]string{",, public ,, max-age=3600 ,,"}, []string{"max-age=60", "no-store"}, []string{",, public ,, max-age=3600 ,,", "no-store"}},
		{[]string{`private="unterminated, max-age=3600`}, []string{"stale-if-error=300"}, []string{`private="unterminated, max-age=3600`, "stale-if-error=300"}},
		{[]string{`private="abc\`}, []string{"stale-if-error=300"}, []string{`private="abc\`, "stale-if-error=300"}},
		{[]string{`a="x, y", b="p, q", max-age=3600`}, []string{"max-age=60", "no-store"}, []string{`a="x, y", b="p, q", max-age=3600`, "no-store"}},
		{[]string{"", "max-age=3600"}, nil, []string{"", "max-age=3600"}},
		{[]string{"", "max-age=3600"}, []string{"stale-while-revalidate=120", "max-age=60"}, []string{"max-age=3600", "stale-while-revalidate=120"}},
	}
	for _, tt := range tests {
		if got := MergeDirectives(tt.base, tt.additions...); !slices.Equal(got, tt.want) {
			t.Errorf("MergeDirectives(%q, %q) = %q, want = %q", tt.base, tt.additions, got, tt.want)
		}
	}
}

var (
	extValue    = regexp.MustCompile("^UTF-8''(?:[A-Za-z0-9!#$&+\\-.^_`|~]|%[0-9A-F]{2})*$")
	disposition = regexp.MustCompile("^attachment; filename=(?:([!#$%&'*+\\-.^_`|~0-9A-Za-z]+)|\"((?:[^\"\\\\]|\\\\.)*)\"); filename\\*=(\\S+)$")
)

// source: src/storage/renderer/renderer.test.ts:88
func TestContentDisposition(t *testing.T) {
	if got, want := ContentDisposition("report.pdf"), "attachment; filename=report.pdf; filename*=UTF-8''report.pdf"; got != want {
		t.Errorf("ContentDisposition = %q, want = %q", got, want)
	}
	if got := ContentDisposition(""); got != "attachment;" {
		t.Errorf("ContentDisposition(\"\") = %q, want = %q", got, "attachment;")
	}
	tests := map[string]string{
		"report.pdf": "report.pdf", "my file.pdf": "my file.pdf", "John's Resume.pdf": "John's Resume.pdf",
		"report(1).pdf": "report(1).pdf", "a*b.txt": "a*b.txt", `a"b\c.txt`: "a_b_c.txt", "a\x7fb.txt": "a_b.txt",
		"😀.png": "_.png", "naïve café.txt": "na_ve caf_.txt", "evil\r\nSet-Cookie: a=b.txt": "evil__Set-Cookie: a=b.txt",
	}
	for name, fallback := range tests {
		h := ContentDisposition(name)
		m := disposition.FindStringSubmatch(h)
		if m == nil || strings.ContainsAny(h, "\r\n\x7f") {
			t.Errorf("ContentDisposition(%q) = %q is malformed", name, h)
			continue
		}
		filename := m[1]
		if filename == "" {
			filename = regexp.MustCompile(`\\(.)`).ReplaceAllString(m[2], "$1")
		}
		decoded, err := url.PathUnescape(strings.TrimPrefix(m[3], "UTF-8''"))
		if !extValue.MatchString(m[3]) || err != nil || decoded != name || filename != fallback {
			t.Errorf("ContentDisposition(%q) = %q: filename %q, decoded %q, want = %q, %q", name, h, filename, decoded, fallback, name)
		}
	}
}

func TestWriteHeaders(t *testing.T) {
	modified := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	asset := Asset{ContentType: "image/png", ETag: `"e1"`, CacheControl: "max-age=3600", LastModified: modified, ContentLength: 10}
	write := func(p CachePolicy, req http.Header, a Asset, d Delivery) (http.Header, int) {
		dst := http.Header{}
		return dst, p.WriteHeaders(dst, req, a, d)
	}

	h, status := write(CachePolicy{}, http.Header{}, asset, Delivery{})
	want := http.Header{
		"Accept-Ranges": {"bytes"}, "Content-Type": {"image/png"}, "Etag": {`"e1"`}, "X-Robots-Tag": {"none"},
		"Last-Modified": {"Fri, 02 Jan 2026 03:04:05 GMT"}, "Content-Length": {"10"}, "Cache-Control": {"max-age=3600"},
	}
	if status != 200 || !equalHeaders(h, want) {
		t.Errorf("WriteHeaders = %d %v, want = 200 %v", status, h, want)
	}

	// source: src/storage/renderer/renderer.test.ts:56
	for cc, want := range map[string]string{"public, max-age=86400, no-transform": "no-transform", "public, max-age=86400": ""} {
		h, _ := write(CachePolicy{SMaxAge: 60}, http.Header{}, Asset{CacheControl: cc, ContentLength: -1}, Delivery{Expires: "Thu, 01 Jan 2099 00:00:00 GMT"})
		if h.Get("Cache-Control") != want || h.Get("Expires") == "" || h.Get("Content-Length") != "" {
			t.Errorf("signed %q: headers = %v, want Cache-Control %q", cc, h, want)
		}
	}

	stale := http.Header{"If-None-Match": {`"old"`}}
	fresh := http.Header{"If-None-Match": {`"e1"`}}
	tests := []struct {
		name   string
		policy CachePolicy
		req    http.Header
		a      Asset
		head   bool
		want   string
	}{
		{"stale client", CachePolicy{}, stale, asset, false, "max-age=3600, stale-while-revalidate=30"},
		{"fresh client", CachePolicy{}, fresh, asset, false, "max-age=3600"},
		{"s-maxage", CachePolicy{SMaxAge: 60}, fresh, asset, false, "max-age=3600, s-maxage=60"},
		{"configured swr", CachePolicy{StaleWhileRevalidate: 120, StaleIfError: 300}, stale, asset, false, "max-age=3600, stale-while-revalidate=120, stale-if-error=300"},
		{"304 from backend", CachePolicy{}, stale, Asset{Status: 304, ETag: `"e1"`, CacheControl: "no-cache"}, false, "no-cache"},
		{"custom etag header", CachePolicy{ETagHeaders: []string{"X-Etag"}}, http.Header{"X-Etag": {`"old"`}}, asset, false, "max-age=3600, stale-while-revalidate=30"},
		{"head without etag", CachePolicy{SMaxAge: 60}, http.Header{}, asset, true, "max-age=3600"},
		{"head stale", CachePolicy{SMaxAge: 60}, stale, asset, true, "max-age=3600, must-revalidate"},
		{"head fresh", CachePolicy{SMaxAge: 60}, fresh, asset, true, "max-age=3600, s-maxage=60"},
		{"no stored cache control", CachePolicy{}, http.Header{}, Asset{ContentLength: -1}, false, ""},
	}
	for _, tt := range tests {
		h, _ := write(tt.policy, tt.req, tt.a, Delivery{Head: tt.head})
		if got := h.Get("Cache-Control"); got != tt.want {
			t.Errorf("%s: Cache-Control = %q, want = %q", tt.name, got, tt.want)
		}
	}

	download := "a b.txt"
	h, status = write(CachePolicy{}, http.Header{"Gstor-Encoding-Protocol": {"opaque-v1"}}, Asset{
		Status: 206, ContentType: "text/HTML; charset=utf-8", ContentEncoding: "gzip", Vary: "Accept",
		ContentRange: "bytes 0-1/10", ContentLength: 2, Transformations: []string{"width:10", "height:20"},
	}, Delivery{Download: &download, XRobotsTag: "noindex"})
	for name, want := range map[string]string{
		"Content-Type": "text/plain", "Gstor-Content-Encoding": "gzip", "Content-Encoding": "",
		"Vary": "Accept, Gstor-Encoding-Protocol", "Content-Range": "bytes 0-1/10",
		"X-Transformations": "width:10,height:20", "X-Robots-Tag": "noindex",
		"Content-Disposition": `attachment; filename="a b.txt"; filename*=UTF-8''a%20b.txt`,
	} {
		if got := h.Get(name); got != want {
			t.Errorf("%s = %q, want = %q", name, got, want)
		}
	}
	if status != 206 {
		t.Errorf("status = %d, want = 206", status)
	}
	h, _ = write(CachePolicy{}, http.Header{}, Asset{ContentEncoding: "br", ContentLength: -1}, Delivery{XRobotsTag: "bogus directive"})
	if h.Get("Content-Encoding") != "br" || h.Get("Vary") != EncodingProtocolHeader || h.Get("X-Robots-Tag") != "none" {
		t.Errorf("encoded headers = %v", h)
	}
	nm := http.Header{}
	WriteNotModified(nm)
	if nm.Get("Vary") != EncodingProtocolHeader {
		t.Errorf("WriteNotModified Vary = %q", nm.Get("Vary"))
	}
}

func equalHeaders(a, b http.Header) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if !slices.Equal(v, b[k]) {
			return false
		}
	}
	return true
}
