package store_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/listing"
)

// listed renders rows as names, with "/" + name for folded prefixes and
// "~" for noncurrent rows and "!" for delete markers.
func listed(objs []core.Object) []string {
	out := make([]string, len(objs))
	for i, o := range objs {
		s := o.Name
		if o.IsPrefix {
			s = "/" + s
		}
		if !o.Current() {
			s += "~"
		}
		if o.IsDeleteMarker {
			s += "!"
		}
		out[i] = s
	}
	return out
}

func TestListObjects(t *testing.T) {
	e := newEnv(t)
	e.bucket(t, "b", core.VersioningDisabled)
	names := []string{"a/1", "a/2", "a/b/3", "b", "c/d/e", "c0", "photo.png", "photos/x"}
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		for _, n := range names {
			if _, err := tx.InsertObject(ctx, write("b", n, "")); err != nil {
				return err
			}
		}
		return nil
	})
	tests := []struct {
		name string
		q    listing.Query
		want []string
	}{
		{"flat", listing.Query{Limit: 100}, names},
		{"limit returns one more", listing.Query{Limit: 2}, []string{"a/1", "a/2", "a/b/3"}},
		// A folded prefix lists one representative row.
		{"folded", listing.Query{Delimiter: "/", Limit: 100}, []string{"a/1", "b", "c/d/e", "c0", "photo.png", "photos/x"}},
		{"folded in prefix", listing.Query{Prefix: "a/", Delimiter: "/", Limit: 100}, []string{"a/1", "a/2", "a/b/3"}},
		{"after a folder", listing.Query{Delimiter: "/", StartAfter: "a/", Limit: 100}, []string{"b", "c/d/e", "c0", "photo.png", "photos/x"}},
		{"after a name", listing.Query{StartAfter: "a/2", Limit: 100}, []string{"a/b/3", "b", "c/d/e", "c0", "photo.png", "photos/x"}},
		{"prefix", listing.Query{Prefix: "photo", Limit: 100}, []string{"photo.png", "photos/x"}},
		{"exact", listing.Query{Prefix: "photo.png", ExactMatch: true, Delimiter: "/", Limit: 100}, []string{"photo.png"}},
		{"exact none", listing.Query{Prefix: "photo", ExactMatch: true, Limit: 100}, []string{}},
		{"descending", listing.Query{SortOrder: listing.Descending, Limit: 100}, reversed(names)},
		{"descending folded", listing.Query{Delimiter: "/", SortOrder: listing.Descending, Limit: 100}, []string{"photos/x", "photo.png", "c0", "c/d/e", "b", "a/b/3"}},
		{"descending after", listing.Query{Delimiter: "/", SortOrder: listing.Descending, StartAfter: "c0", Limit: 100}, []string{"c/d/e", "b", "a/b/3"}},
		{"by created_at folded", listing.Query{Delimiter: "/", SortColumn: listing.SortByCreatedAt, Limit: 100}, []string{"/a/", "b", "/c/", "c0", "photo.png", "/photos/"}},
		{"by updated_at", listing.Query{Prefix: "a/", SortColumn: listing.SortByUpdatedAt, Limit: 1}, []string{"a/1", "a/2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e.must(t, func(ctx context.Context, tx core.Tx) error {
				got, err := tx.ListObjects(ctx, "b", tt.q)
				if err != nil {
					return err
				}
				if g := listed(got); !slices.Equal(g, tt.want) {
					t.Errorf("ListObjects = %v, want = %v", g, tt.want)
				}
				return nil
			})
		})
	}
}

func reversed(s []string) []string {
	out := slices.Clone(s)
	slices.Reverse(out)
	return out
}

func TestListByTime(t *testing.T) {
	e := newEnv(t)
	e.bucket(t, "b", core.VersioningDisabled)
	// One transaction each, so that created_at increases.
	for _, n := range []string{"z", "dir/2", "a", "dir/1"} {
		e.must(t, func(ctx context.Context, tx core.Tx) error {
			_, err := tx.InsertObject(ctx, write("b", n, ""))
			return err
		})
	}
	list := func(q listing.Query) []core.Object {
		var out []core.Object
		e.must(t, func(ctx context.Context, tx core.Tx) error {
			var err error
			out, err = tx.ListObjects(ctx, "b", q)
			return err
		})
		return out
	}
	q := listing.Query{SortColumn: listing.SortByCreatedAt, Delimiter: "/", Limit: 100}
	all := list(q)
	if g, want := listed(all), []string{"z", "/dir/", "a"}; !slices.Equal(g, want) {
		t.Fatalf("by created_at = %v, want = %v", g, want)
	}
	q.SortOrder = listing.Descending
	if g, want := listed(list(q)), []string{"a", "/dir/", "z"}; !slices.Equal(g, want) {
		t.Errorf("by created_at descending = %v, want = %v", g, want)
	}
	// Resume after the folder, by its time and name.
	q.SortOrder = listing.Ascending
	q.StartAfter, q.SortColumnAfter = all[1].Name, all[1].CreatedAt.Format(time.RFC3339Nano)
	if g, want := listed(list(q)), []string{"a"}; !slices.Equal(g, want) {
		t.Errorf("by created_at after the folder = %v, want = %v", g, want)
	}
}

func TestListVersions(t *testing.T) {
	e := newEnv(t)
	e.bucket(t, "b", core.VersioningEnabled)
	var versions []string
	// Each in its own transaction, so that archived_at orders them.
	for _, n := range []string{"k", "k", "j"} {
		e.must(t, func(ctx context.Context, tx core.Tx) error {
			r, err := tx.WriteObject(ctx, write("b", n, ""), core.VersioningEnabled)
			versions = append(versions, r.Object.Version)
			return err
		})
	}
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		_, err := tx.DeleteCurrent(ctx, "b", []string{"j"}, core.DeleteOptions{Status: core.VersioningEnabled})
		return err
	})
	tests := []struct {
		name string
		q    listing.Query
		want []string
	}{
		{"current", listing.Query{Limit: 100}, []string{"k"}},
		{"with markers", listing.Query{Limit: 100, DeleteMarkers: listing.Include}, []string{"j!", "k"}},
		{"all versions", listing.Query{Limit: 100, NoncurrentVersions: listing.Include, DeleteMarkers: listing.Include}, []string{"j!", "j~", "k", "k~"}},
		{"noncurrent only", listing.Query{Limit: 100, NoncurrentVersions: listing.Only}, []string{"j~", "k~"}},
		{"markers only", listing.Query{Limit: 100, NoncurrentVersions: listing.Include, DeleteMarkers: listing.Only}, []string{"j!"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e.must(t, func(ctx context.Context, tx core.Tx) error {
				got, err := tx.ListObjects(ctx, "b", tt.q)
				if err != nil {
					return err
				}
				if g := listed(got); !slices.Equal(g, tt.want) {
					t.Errorf("ListObjects = %v, want = %v", g, tt.want)
				}
				return nil
			})
		})
	}

	// Resuming within a name continues after the given version.
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		q := listing.Query{Limit: 100, NoncurrentVersions: listing.Include, DeleteMarkers: listing.Include}
		all, err := tx.ListObjects(ctx, "b", q)
		if err != nil {
			return err
		}
		for i := range all[:len(all)-1] {
			at := "infinity"
			if all[i].ArchivedAt != nil {
				at = all[i].ArchivedAt.Format(time.RFC3339Nano)
			}
			q.StartAfter, q.AfterVersion, q.AfterArchivedAt = all[i].Name, all[i].Version, at
			rest, err := tx.ListObjects(ctx, "b", q)
			if err != nil {
				return err
			}
			if g, want := listed(rest), listed(all[i+1:]); !slices.Equal(g, want) {
				t.Errorf("after row %d = %v, want = %v", i, g, want)
			}
		}
		return nil
	})
}
