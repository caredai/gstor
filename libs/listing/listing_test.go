package listing

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func ptr[T any](v T) *T { return &v }

func TestTokenRoundTrip(t *testing.T) {
	tok := Token{
		StartAfter: "a/b.txt", SortOrder: Descending, SortColumn: SortByUpdatedAt,
		SortColumnAfter: "2026-01-01T00:00:00.000Z", AfterVersion: "v1", AfterArchivedAt: "infinity",
		NoncurrentVersions: Include, DeleteMarkers: Only, ExactMatch: true,
	}
	got, err := DecodeToken(tok.Encode(), false)
	if err != nil || got != tok {
		t.Errorf("DecodeToken(Encode(%+v)) = %+v, %v", tok, got, err)
	}
	// source: src/test/object-list-v2.test.ts:634
	def := defaultToken()
	def.StartAfter = "x"
	raw, _ := base64.StdEncoding.DecodeString(def.Encode())
	if string(raw) != "l:x" {
		t.Errorf("default token encodes as %q, want = %q", raw, "l:x")
	}
	// source: src/test/object-list-v2.test.ts:713
	def.NoncurrentVersions = Include
	raw, _ = base64.StdEncoding.DecodeString(def.Encode())
	if string(raw) != "l:x\nn:include" {
		t.Errorf("token encodes as %q, want = %q", raw, "l:x\nn:include")
	}
}

func TestDecodeTokenErrors(t *testing.T) {
	for _, s := range []string{
		"%%%",
		b64("o:sideways"), // source: src/test/object-list-v2.test.ts:674
		b64("c:metadata"),
		b64("e:invalid"), // source: src/test/object-list-v2.test.ts:736
		b64("n:sometimes"),
		b64("x:1"),
		b64("l:a\nl:b"),
		b64("nonsense"),
		b64("l:a\n"),
	} {
		if _, err := DecodeToken(s, false); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("DecodeToken(%q) = %v, want = ErrInvalidToken", s, err)
		}
	}
	// S3 tokens carry only the start-after name.
	if got, err := DecodeToken(b64("l:a b"), true); err != nil || got.StartAfter != "a b" {
		t.Errorf("DecodeToken(s3) = %+v, %v", got, err)
	}
	for _, s := range []string{b64("l:a\no:asc"), b64("l:a\nn:include")} {
		if _, err := DecodeToken(s, true); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("DecodeToken(%q, s3) = %v, want = ErrInvalidToken", s, err)
		}
	}
}

// source: src/storage/protocols/s3/s3-handler.ts:60
func TestBucketToken(t *testing.T) {
	if got, err := DecodeBucketToken(EncodeBucketToken("my-bucket")); err != nil || got != "my-bucket" {
		t.Errorf("DecodeBucketToken = %q, %v", got, err)
	}
	for _, s := range []string{b64("a\x00b"), "YQ", "%%%"} {
		if _, err := DecodeBucketToken(s); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("DecodeBucketToken(%q) = %v, want = ErrInvalidToken", s, err)
		}
	}
}

func TestResolve(t *testing.T) {
	q, err := Resolve(Request{MaxKeys: 5000, StartAfter: "s", SortColumn: SortByCreatedAt, SortOrder: Descending})
	if err != nil || q.Limit != MaxKeys || q.StartAfter != "s" || q.Resuming || q.SortColumn != SortByCreatedAt ||
		q.NoncurrentVersions != Exclude || q.DeleteMarkers != Exclude || q.ExactMatch {
		t.Errorf("Resolve = %+v, %v", q, err)
	}
	// The token's sort options silently win over the request's.
	tok := Token{StartAfter: "k", SortOrder: Descending, SortColumn: SortByUpdatedAt, SortColumnAfter: "t", NoncurrentVersions: Include, DeleteMarkers: Exclude}
	q, err = Resolve(Request{Token: tok.Encode(), MaxKeys: 10, SortColumn: SortByName, StartAfter: "ignored"})
	if err != nil || q.StartAfter != "k" || !q.Resuming || q.SortColumn != SortByUpdatedAt || q.SortOrder != Descending ||
		q.SortColumnAfter != "t" || q.NoncurrentVersions != Include || !q.MultiRow() || q.Limit != 10 {
		t.Errorf("Resolve with token = %+v, %v", q, err)
	}
	// source: src/test/object-list-v2.test.ts:2602
	if _, err := Resolve(Request{Token: tok.Encode(), NoncurrentVersions: Include}); err != nil {
		t.Errorf("resent matching filter = %v", err)
	}
	// source: src/test/object-list-v2.test.ts:657
	var pe *ParameterError
	if _, err := Resolve(Request{Token: tok.Encode(), NoncurrentVersions: Only}); !errors.As(err, &pe) || pe.Name != "noncurrentVersions" {
		t.Errorf("changed filter = %v, want ParameterError", err)
	}
	if _, err := Resolve(Request{Token: tok.Encode(), DeleteMarkers: Include}); !errors.As(err, &pe) || pe.Name != "deleteMarkers" {
		t.Errorf("changed delete markers = %v, want ParameterError", err)
	}
	if _, err := Resolve(Request{Token: tok.Encode(), ExactMatch: ptr(true)}); !errors.As(err, &pe) || pe.Name != "exactMatch" {
		t.Errorf("changed exactMatch = %v, want ParameterError", err)
	}
	// source: src/test/object-list-v2.test.ts:692
	exact := b64("l:cursor-key\ne:true")
	if _, err := Resolve(Request{Token: exact, Prefix: ptr("different-key"), ExactMatch: ptr(true)}); !errors.As(err, &pe) || pe.Name != "prefix" ||
		!strings.Contains(pe.Message, `(expected "cursor-key")`) {
		t.Errorf("changed exact-match prefix = %v, want ParameterError", err)
	}
	if q, err := Resolve(Request{Token: exact, Prefix: ptr("cursor-key")}); err != nil || !q.ExactMatch || q.Folding() {
		t.Errorf("exact-match page 2 = %+v, %v", q, err)
	}
	if _, err := Resolve(Request{Token: "%%%"}); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("bad token = %v", err)
	}
	// A token without a start-after name keeps the request's.
	if q, err := Resolve(Request{Token: b64("n:only"), StartAfter: "s"}); err != nil || q.StartAfter != "s" || q.Resuming {
		t.Errorf("token without start-after = %+v, %v", q, err)
	}
}

type obj struct {
	name    string
	folder  bool
	version string
	at      time.Time
	arch    *time.Time
}

func rowOf(o obj) Row {
	return Row{Name: o.name, Folder: o.folder, Version: o.version, CreatedAt: o.at, UpdatedAt: o.at.Add(time.Second), ArchivedAt: o.arch}
}

func names(es []Entry[obj]) []string {
	var out []string
	for _, e := range es {
		if e.Folder != "" {
			out = append(out, e.Folder)
		} else {
			out = append(out, e.Item.name)
		}
	}
	return out
}

func TestFinish(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 678e6, time.UTC)
	rows := []obj{
		{name: "p/a.txt", at: at},
		{name: "p/d1/x", at: at},
		{name: "p/d1/y", at: at},
		{name: "p/d2", folder: true, at: at},
		{name: "p/z.txt", at: at},
	}
	q := Query{Prefix: "p/", Delimiter: "/", Limit: 2}
	p := Finish(q, rows, rowOf)
	if got := strings.Join(names(p.Objects), ","); got != "p/a.txt" {
		t.Errorf("objects = %s", got)
	}
	if got := strings.Join(names(p.Folders), ","); got != "p/d1/" {
		t.Errorf("folders = %s", got)
	}
	tok, _ := DecodeToken(p.NextToken, false)
	if !p.HasNext || p.NextKey != "p/d1/" || tok.StartAfter != "p/d1/" {
		t.Errorf("page = %+v, token %+v", p, tok)
	}

	q.Limit = 10
	p = Finish(q, rows, rowOf)
	if got := strings.Join(names(p.Folders), ","); p.HasNext || p.NextToken != "" || got != "p/d1/,p/d2/" {
		t.Errorf("last page = %+v, folders %s", p, got)
	}
	if p.Folders[0].Item.name != "p/d1/x" {
		t.Errorf("folder carries row %q, want = the first row under it", p.Folders[0].Item.name)
	}

	// Exact matches and flat listings do not fold.
	for _, q := range []Query{{Prefix: "p/", Delimiter: "/", Limit: 10, ExactMatch: true}, {Prefix: "p/", Limit: 10}} {
		if p := Finish(q, rows[:3], rowOf); len(p.Objects) != 3 {
			t.Errorf("Finish(%+v) objects = %v", q, names(p.Objects))
		}
	}

	// Non-name sorts and multi-row listings record their tiebreaks.
	arch := at.Add(time.Hour)
	q = Query{Limit: 1, SortColumn: SortByUpdatedAt, SortOrder: Descending, NoncurrentVersions: Include}
	p = Finish(q, []obj{{name: "k", version: "v2", at: at, arch: &arch}, {name: "k", version: "v1", at: at}}, rowOf)
	tok, _ = DecodeToken(p.NextToken, false)
	want := Token{
		StartAfter: "k", SortOrder: Descending, SortColumn: SortByUpdatedAt, SortColumnAfter: "2026-01-02T03:04:06.678Z",
		AfterVersion: "v2", AfterArchivedAt: "2026-01-02T04:04:05.678Z", NoncurrentVersions: Include, DeleteMarkers: Exclude,
	}
	if tok != want {
		t.Errorf("token = %+v, want = %+v", tok, want)
	}
	q = Query{Limit: 1, SortColumn: SortByName, NoncurrentVersions: Only, ExactMatch: true}
	p = Finish(q, []obj{{name: "k", version: "v2", at: at}, {name: "k", version: "v1", at: at}}, rowOf)
	tok, _ = DecodeToken(p.NextToken, false)
	if tok.AfterArchivedAt != "infinity" || tok.SortColumnAfter != "" || !tok.ExactMatch {
		t.Errorf("current-version token = %+v", tok)
	}
}

func TestCommonPrefix(t *testing.T) {
	tests := []struct {
		name, prefix, delim, want string
		ok                        bool
	}{
		{"a/b/c", "", "/", "a/", true},
		{"a/b/c", "a/", "/", "a/b/", true},
		{"a/b", "a/", "/", "", false},
		{"a--b--c", "a", "--", "a--", true},
		{"x/y", "a/", "/", "", false},
		{"a/b", "", "", "", false},
	}
	for _, tt := range tests {
		if got, ok := CommonPrefix(tt.name, tt.prefix, tt.delim); got != tt.want || ok != tt.ok {
			t.Errorf("CommonPrefix(%q, %q, %q) = %q, %v, want = %q, %v", tt.name, tt.prefix, tt.delim, got, ok, tt.want, tt.ok)
		}
	}
}
