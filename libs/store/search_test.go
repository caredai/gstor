package store_test

import (
	"context"
	"slices"
	"testing"

	"github.com/caredai/gstor/libs/core"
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
