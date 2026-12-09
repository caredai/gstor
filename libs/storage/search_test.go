package storage_test

import (
	"context"
	"slices"
	"testing"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/storage"
)

func TestSearch(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, nil)
	e.bucket(t, "b", "")
	for _, n := range []string{"curlimage.jpg", "folder/only_uid.jpg", "folder/sub/x", "folder/UPPER/y", "public/a.png"} {
		e.upload(t, "b", n, "x", false)
	}
	names := func(entries []storage.SearchEntry) []string {
		out := []string{}
		for _, e := range entries {
			if e.Object == nil {
				out = append(out, "/"+e.Name)
			} else {
				out = append(out, e.Name+"="+e.Object.Name)
			}
		}
		return out
	}
	tests := []struct {
		name string
		r    storage.SearchRequest
		want []string
	}{
		{"root", storage.SearchRequest{}, []string{"curlimage.jpg=curlimage.jpg", "/folder", "/public"}},
		// The prefix is a folder: a '/' is appended.
		// source: src/test/object.test.ts:4233
		{"folder", storage.SearchRequest{Prefix: "folder"}, []string{"only_uid.jpg=folder/only_uid.jpg", "/sub", "/UPPER"}},
		{"by time", storage.SearchRequest{SortColumn: core.SearchByUpdatedAt, Descending: true}, []string{"/public", "/folder", "curlimage.jpg=curlimage.jpg"}},
		{"exact", storage.SearchRequest{Prefix: "public/a.png", ExactMatch: true}, []string{"public/a.png=public/a.png"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := e.svc.Search(ctx, "b", tt.r)
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if g := names(got); !slices.Equal(g, tt.want) {
				t.Errorf("Search() = %v, want = %v", g, tt.want)
			}
		})
	}

	for _, r := range []storage.SearchRequest{
		{Limit: -1},
		{Offset: -1},
		{SortColumn: "size"},
		{DeleteMarkers: "some"},
	} {
		_, err := e.svc.Search(ctx, "b", r)
		wantCode(t, err, core.CodeInvalidParameter)
	}
	_, err := e.svc.Search(ctx, "nope", storage.SearchRequest{})
	wantCode(t, err, core.CodeNoSuchBucket)
}
