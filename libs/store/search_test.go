package store_test

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/listing"
)

func TestSearchObjects(t *testing.T) {
	e := newEnv(t)
	e.bucket(t, "b", core.VersioningDisabled)
	names := []string{
		"curlimage.jpg", "folder/only_uid.jpg", "folder/subfolder/x", "folder/UPPER-folder/y",
		"public/sadcat-upload.png", "public/sadcat-upload23.png",
	}
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		for _, n := range names {
			if _, err := tx.InsertObject(ctx, write("b", n, "")); err != nil {
				return err
			}
		}
		return nil
	})
	q := func(prefix string, mod func(*core.SearchQuery)) core.SearchQuery {
		s := core.SearchQuery{Prefix: prefix, Limit: 100, SortColumn: core.SearchByName}
		if mod != nil {
			mod(&s)
		}
		return s
	}
	tests := []struct {
		name string
		q    core.SearchQuery
		want []string
	}{
		// source: src/test/object.test.ts:4209
		{"root", q("", nil), []string{"curlimage.jpg", "/folder", "/public"}},
		// source: src/test/object.test.ts:4233
		{"subfolder", q("folder/", nil), []string{"only_uid.jpg", "/subfolder", "/UPPER-folder"}},
		// source: src/test/object.test.ts:4255
		{"missing prefix", q("notfound/", nil), []string{}},
		// source: src/test/object.test.ts:4273
		{"limit", q("", func(s *core.SearchQuery) { s.Limit = 2 }), []string{"curlimage.jpg", "/folder"}},
		{"offset", q("", func(s *core.SearchQuery) { s.Limit, s.Offset = 1, 1 }), []string{"/folder"}},
		// source: src/test/object.test.ts:4321
		{"case insensitive", q("PUBLIC/", nil), []string{"sadcat-upload.png", "sadcat-upload23.png"}},
		// source: src/test/object.test.ts:4363
		{"descending", q("public/", func(s *core.SearchQuery) { s.Descending = true }), []string{"sadcat-upload23.png", "sadcat-upload.png"}},
		{"search", q("public/", func(s *core.SearchQuery) { s.Search = "SADCAT-UPLOAD2" }), []string{"sadcat-upload23.png"}},
		{"search folder", q("folder/", func(s *core.SearchQuery) { s.Search = "sub" }), []string{"/subfolder"}},
		{"folders first by time", q("", func(s *core.SearchQuery) { s.SortColumn = core.SearchByCreatedAt }), []string{"/folder", "/public", "curlimage.jpg"}},
		// source: src/test/object.test.ts:4406
		{"percent is literal", q("%/", func(s *core.SearchQuery) { s.SortColumn = core.SearchByCreatedAt }), []string{}},
		{"exact", q("public/sadcat-upload.png", func(s *core.SearchQuery) { s.ExactMatch = true }), []string{"public/sadcat-upload.png"}},
		{"exact none", q("public/sadcat", func(s *core.SearchQuery) { s.ExactMatch = true }), []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e.must(t, func(ctx context.Context, tx core.Tx) error {
				got, err := tx.SearchObjects(ctx, "b", tt.q)
				if err != nil {
					return err
				}
				if g := listed(got); !slices.Equal(g, tt.want) {
					t.Errorf("SearchObjects = %v, want = %v", g, tt.want)
				}
				return nil
			})
		})
	}
}

func TestBucketSizes(t *testing.T) {
	e := newEnv(t)
	e.bucket(t, "a", core.VersioningDisabled)
	e.bucket(t, "v", core.VersioningEnabled)
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		for _, n := range []string{"x", "y"} {
			if _, err := tx.InsertObject(ctx, write("a", n, "")); err != nil {
				return err
			}
		}
		for range 2 {
			if _, err := tx.WriteObject(ctx, write("v", "k", ""), core.VersioningEnabled); err != nil {
				return err
			}
		}
		_, err := tx.DeleteCurrent(ctx, "v", []string{"k"}, core.DeleteOptions{Status: core.VersioningEnabled})
		return err
	})
	tests := []struct {
		noncurrent, markers listing.FilterMode
		want                string
	}{
		// source: migrations/tenant/0070-list-objects-with-versions.sql:1633
		{listing.Include, listing.Include, "a=2 v=2"},
		{listing.Exclude, listing.Include, "a=2 v=0"},
		{listing.Exclude, listing.Exclude, "a=2"},
		{listing.Only, listing.Exclude, "v=2"},
		{listing.Include, listing.Only, "v=0"},
	}
	for _, tt := range tests {
		e.must(t, func(ctx context.Context, tx core.Tx) error {
			sizes, err := tx.BucketSizes(ctx, tt.noncurrent, tt.markers)
			if err != nil {
				return err
			}
			var got []string
			for _, s := range sizes {
				got = append(got, fmt.Sprintf("%s=%d", s.BucketID, s.Size))
			}
			if g := strings.Join(got, " "); g != tt.want {
				t.Errorf("BucketSizes(%s, %s) = %q, want = %q", tt.noncurrent, tt.markers, g, tt.want)
			}
			return nil
		})
	}
}

func TestScanVersions(t *testing.T) {
	e := newEnv(t)
	e.bucket(t, "v", core.VersioningEnabled)
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		for _, n := range []string{"a", "a!b", "a", "z"} {
			w := write("v", n, "")
			w.Version = n + "-" + strconv.Itoa(len(n))
			if n == "a" {
				w.Version = core.NewUUID()
			}
			if _, err := tx.WriteObject(ctx, w, core.VersioningEnabled); err != nil {
				return err
			}
		}
		_, err := tx.DeleteCurrent(ctx, "v", []string{"z"}, core.DeleteOptions{Status: core.VersioningEnabled})
		return err
	})
	var got []string
	for k, err := range e.db.Scoped(core.Scope{}).ScanVersions(t.Context(), "v") {
		if err != nil {
			t.Fatal(err)
		}
		if k.Size != 1 || k.CreatedAt.IsZero() {
			t.Errorf("ScanVersions %s = %+v", k.Name, k)
		}
		got = append(got, k.Name)
	}
	// Backend key order: "a!b/…" before "a/…"; the delete marker of z is
	// left out, its version is not.
	if want := []string{"a!b", "a", "a", "z"}; !slices.Equal(got, want) {
		t.Errorf("ScanVersions = %v, want = %v", got, want)
	}
	for range e.db.Scoped(core.Scope{}).ScanVersions(t.Context(), "v") {
		break
	}
}
