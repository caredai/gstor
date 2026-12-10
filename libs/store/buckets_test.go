package store_test

import (
	"context"
	"slices"
	"testing"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/lifecycle"
)

func ptr[T any](v T) *T { return &v }

func TestBuckets(t *testing.T) {
	e := newEnv(t)
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		for _, id := range []string{"beta", "alpha", "gamma_1", "gammax1"} {
			if _, err := tx.CreateBucket(ctx, core.Bucket{ID: id, Name: id, OwnerID: "u1"}); err != nil {
				return err
			}
		}
		_, err := tx.CreateBucket(ctx, core.Bucket{ID: "alpha", Name: "alpha"})
		wantCode(t, err, core.CodeBucketAlreadyExists)
		return nil
	})

	e.must(t, func(ctx context.Context, tx core.Tx) error {
		b, err := tx.FindBucket(ctx, "alpha", core.LockNone)
		if err != nil {
			return err
		}
		if b.OwnerID != "u1" || b.Type != core.BucketStandard || b.Versioning != core.VersioningDisabled || b.CreatedAt.IsZero() {
			t.Errorf("FindBucket = %+v", b)
		}
		bs, err := tx.FindBuckets(ctx, []string{"gamma_1", "alpha", "none"}, core.LockShare)
		if err != nil {
			return err
		}
		if got := ids(bs); !slices.Equal(got, []string{"alpha", "gamma_1"}) {
			t.Errorf("FindBuckets = %v, want = [alpha gamma_1]", got)
		}
		return nil
	})

	tests := []struct {
		name string
		opts core.BucketListOptions
		want []string
	}{
		{"all", core.BucketListOptions{}, []string{"alpha", "beta", "gamma_1", "gammax1"}},
		{"descending", core.BucketListOptions{Descending: true, Limit: 2}, []string{"gammax1", "gamma_1"}},
		{"offset", core.BucketListOptions{Limit: 2, Offset: 1}, []string{"beta", "gamma_1"}},
		// The underscore is literal, not a LIKE wildcard.
		// source: src/test/search-filters.test.ts:21, :35
		{"search", core.BucketListOptions{Search: "A_"}, []string{"gamma_1"}},
		{"search percent", core.BucketListOptions{Search: "%"}, nil},
		{"prefix", core.BucketListOptions{Prefix: ptr("gam")}, []string{"gamma_1", "gammax1"}},
		{"start after", core.BucketListOptions{StartAfter: "beta"}, []string{"gamma_1", "gammax1"}},
		{"created at", core.BucketListOptions{SortColumn: "created_at"}, []string{"alpha", "beta", "gamma_1", "gammax1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := e.caller(t, user2, func(ctx context.Context, tx core.Tx) error {
				bs, err := tx.ListBuckets(ctx, tt.opts)
				if err != nil {
					return err
				}
				got := ids(bs)
				if tt.opts.SortColumn == "created_at" {
					// One transaction created them: the same now().
					slices.Sort(got)
				}
				if !slices.Equal(got, tt.want) {
					t.Errorf("ListBuckets = %v, want = %v", got, tt.want)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func ids(bs []core.Bucket) []string {
	out := make([]string, len(bs))
	for i, b := range bs {
		out[i] = b.ID
	}
	return out
}

func TestUpdateBucket(t *testing.T) {
	e := newEnv(t)
	e.bucket(t, "b", core.VersioningDisabled)
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		before, after, err := tx.UpdateBucket(ctx, "b", core.BucketUpdate{
			Public: ptr(true), FileSizeLimit: ptr(int64(10)), AllowedMimeTypes: []string{"image/*"},
		})
		if err != nil {
			return err
		}
		if before.Public || !after.Public || *after.FileSizeLimit != 10 || !slices.Equal(after.AllowedMimeTypes, []string{"image/*"}) {
			t.Errorf("UpdateBucket = %+v -> %+v", before, after)
		}
		_, after, err = tx.UpdateBucket(ctx, "b", core.BucketUpdate{ClearFileSizeLimit: true, ClearAllowedMimeTypes: true})
		if err != nil {
			return err
		}
		if !after.Public || after.FileSizeLimit != nil || after.AllowedMimeTypes != nil {
			t.Errorf("cleared bucket = %+v", after)
		}
		_, _, err = tx.UpdateBucket(ctx, "none", core.BucketUpdate{Public: ptr(true)})
		wantCode(t, err, core.CodeNoSuchBucket)
		return nil
	})
}

func TestVersioningTransitions(t *testing.T) {
	tests := []struct {
		from, to core.VersioningStatus
		ok       bool
	}{
		{core.VersioningDisabled, core.VersioningEnabled, true},
		{core.VersioningDisabled, core.VersioningSuspended, false},
		{core.VersioningEnabled, core.VersioningSuspended, true},
		{core.VersioningEnabled, core.VersioningDisabled, false},
		{core.VersioningSuspended, core.VersioningEnabled, true},
		{core.VersioningSuspended, core.VersioningDisabled, false},
	}
	for _, tt := range tests {
		t.Run(string(tt.from)+"-"+string(tt.to), func(t *testing.T) {
			e := newEnv(t)
			e.bucket(t, "b", core.VersioningDisabled)
			if tt.from == core.VersioningSuspended {
				e.bucket(t, "s", core.VersioningEnabled)
			}
			err := e.db.Scoped(service).Service(t.Context(), func(ctx context.Context, tx core.Tx) error {
				for _, s := range path(tt.from) {
					if _, _, err := tx.UpdateBucket(ctx, "b", core.BucketUpdate{Versioning: &s}); err != nil {
						t.Fatalf("set up %s: %v", s, err)
					}
				}
				_, after, err := tx.UpdateBucket(ctx, "b", core.BucketUpdate{Versioning: &tt.to})
				if err == nil && after.Versioning != tt.to {
					t.Errorf("versioning = %s, want = %s", after.Versioning, tt.to)
				}
				return err
			})
			if tt.ok && err != nil {
				t.Fatalf("error = %v, want nil", err)
			}
			if !tt.ok {
				wantCode(t, err, core.CodeIllegalVersioning)
			}
		})
	}
}

// path returns the transitions from DISABLED to status.
func path(status core.VersioningStatus) []core.VersioningStatus {
	switch status {
	case core.VersioningEnabled:
		return []core.VersioningStatus{core.VersioningEnabled}
	case core.VersioningSuspended:
		return []core.VersioningStatus{core.VersioningEnabled, core.VersioningSuspended}
	}
	return nil
}

func TestVersioningTrigger(t *testing.T) {
	// The trigger guards the column for writers that bypass the store.
	e := newEnv(t)
	e.bucket(t, "b", core.VersioningEnabled)
	_, err := e.pool.Exec(t.Context(), `UPDATE storage.buckets SET versioning_status = 'DISABLED'`)
	if err == nil {
		t.Fatal("UPDATE to DISABLED succeeded, want an error")
	}
}

func TestDeleteBucket(t *testing.T) {
	e := newEnv(t)
	e.bucket(t, "b", core.VersioningDisabled)
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		_, err := tx.InsertObject(ctx, write("b", "x", ""))
		return err
	})
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		n, err := tx.CountObjects(ctx, "b", 10)
		if err != nil || n != 1 {
			t.Errorf("CountObjects = %d, %v, want = 1", n, err)
		}
		_, err = tx.DeleteBucket(ctx, "b")
		wantCode(t, err, core.CodeBucketNotEmpty)
		return nil
	})
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		if _, err := tx.DeleteCurrent(ctx, "b", []string{"x"}, core.DeleteOptions{Status: core.VersioningDisabled}); err != nil {
			return err
		}
		ok, err := tx.DeleteBucket(ctx, "b")
		if err != nil || !ok {
			t.Errorf("DeleteBucket = %v, %v, want = true", ok, err)
		}
		ok, err = tx.DeleteBucket(ctx, "b")
		if err != nil || ok {
			t.Errorf("DeleteBucket again = %v, %v, want = false", ok, err)
		}
		return nil
	})
}

func TestLifecycle(t *testing.T) {
	e := newEnv(t)
	e.bucket(t, "owned", core.VersioningEnabled)
	e.bucket(t, "other", core.VersioningEnabled)
	cfg := lifecycle.Configuration{Rules: []lifecycle.Rule{
		{ID: "a", Status: lifecycle.StatusEnabled, NoncurrentDays: 3},
		{ID: "b", Status: lifecycle.StatusEnabled, NoncurrentDays: 7, NewerNoncurrentVersions: 2},
	}}

	var gen string
	if err := e.caller(t, user1, func(ctx context.Context, tx core.Tx) error {
		lc, err := tx.PutLifecycle(ctx, "owned", cfg)
		if err != nil {
			return err
		}
		if lc.Generation == "" || !lifecycle.Equal(lc.Configuration, cfg) || lc.Versioning != core.VersioningEnabled {
			t.Errorf("PutLifecycle = %+v", lc)
		}
		gen = lc.Generation
		return nil
	}); err != nil {
		t.Fatalf("PutLifecycle as permitted caller: %v", err)
	}

	// An equivalent configuration in another order keeps the generation.
	swapped := lifecycle.Configuration{Rules: []lifecycle.Rule{cfg.Rules[1], cfg.Rules[0]}}
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		lc, err := tx.PutLifecycle(ctx, "owned", swapped)
		if err != nil {
			return err
		}
		if lc.Generation != gen || lc.Configuration.Rules[0].ID != "a" {
			t.Errorf("equivalent PutLifecycle = %+v, want generation %s and original order", lc, gen)
		}
		return nil
	})

	// The policy refuses u2, and refuses u1 on another bucket; the columns
	// are not writable directly even where the policy allows the update.
	for _, c := range []struct {
		scope  core.Scope
		bucket string
	}{{user2, "owned"}, {user1, "other"}} {
		err := e.caller(t, c.scope, func(ctx context.Context, tx core.Tx) error {
			_, err := tx.PutLifecycle(ctx, c.bucket, cfg)
			return err
		})
		wantCode(t, err, core.CodeAccessDenied)
	}
	_, err := e.pool.Exec(t.Context(), `SET ROLE authenticated;
		SELECT set_config('request.jwt.claim.sub', 'u1', false);
		UPDATE storage.buckets SET lifecycle_configuration = NULL WHERE id = 'owned'`)
	if err == nil {
		t.Error("direct lifecycle UPDATE as caller succeeded, want an error")
	}

	e.must(t, func(ctx context.Context, tx core.Tx) error {
		lc, err := tx.DeleteLifecycle(ctx, "owned")
		if err != nil {
			return err
		}
		if lc.Configuration != nil || lc.Generation != "" {
			t.Errorf("DeleteLifecycle = %+v, want none", lc)
		}
		_, err = tx.FindLifecycle(ctx, "none")
		wantCode(t, err, core.CodeNoSuchBucket)
		return nil
	})
}
