package control

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

// source: src/test/tenant-s3-credentials.test.ts:310, :333, :385
// source: src/test/tenant.test.ts:1115, :1251, :1297
func TestCached(t *testing.T) {
	ctx := t.Context()

	t.Run("concurrent lookups share a load", func(t *testing.T) {
		c := NewCache(nil)
		m := map[string]string{}
		var loads atomic.Int32
		release := make(chan struct{})
		fetch := func(context.Context) (string, error) {
			loads.Add(1)
			<-release
			return "v", nil
		}
		var wg sync.WaitGroup
		got := make([]string, 8)
		for i := range got {
			wg.Go(func() {
				v, err := cached(ctx, c, m, &c.stats.Tenants, "k", fetch)
				if err != nil {
					t.Error(err)
				}
				got[i] = v
			})
		}
		for loads.Load() == 0 {
			// Wait for the first load to start.
		}
		close(release)
		wg.Wait()
		if n := loads.Load(); n != 1 {
			t.Errorf("loads = %d, want = 1", n)
		}
		for _, v := range got {
			if v != "v" {
				t.Errorf("value = %q, want = v", v)
			}
		}
		if v, err := cached(ctx, c, m, &c.stats.Tenants, "k", func(context.Context) (string, error) { return "", errors.New("loaded again") }); err != nil || v != "v" {
			t.Errorf("cached lookup = %q, %v", v, err)
		}
		// Lookups that came after the load ended are hits.
		if st := c.Stats().Tenants; st.Misses != 1 || st.Hits+st.Shared != 8 || st.Errors != 0 {
			t.Errorf("stats = %+v, want = 1 miss and 8 hits or shared lookups", st)
		}
	})

	for _, fail := range []bool{false, true} {
		name := "an invalidated load is not kept"
		if fail {
			name = "an invalidated failing load is retried"
		}
		t.Run(name, func(t *testing.T) {
			c := NewCache(nil)
			m := map[string]string{}
			var loads atomic.Int32
			fetch := func(context.Context) (string, error) {
				if loads.Add(1) == 1 {
					// The entry changes while it is read.
					c.Invalidate("t")
					if fail {
						return "", errors.New("boom")
					}
					return "old", nil
				}
				return "new", nil
			}
			v, err := cached(ctx, c, m, &c.stats.Tenants, "k", fetch)
			if err != nil || v != "new" {
				t.Errorf("lookup = %q, %v, want = new", v, err)
			}
			if n := loads.Load(); n != 2 {
				t.Errorf("loads = %d, want = 2", n)
			}
			if m["k"] != "new" {
				t.Errorf("cached = %q, want = new", m["k"])
			}
		})
	}

	t.Run("invalidations that never stop give up caching", func(t *testing.T) {
		c := NewCache(nil)
		m := map[string]string{}
		var loads atomic.Int32
		v, err := cached(ctx, c, m, &c.stats.Tenants, "k", func(context.Context) (string, error) {
			loads.Add(1)
			c.Invalidate("")
			return "v", nil
		})
		if err != nil || v != "v" {
			t.Errorf("lookup = %q, %v", v, err)
		}
		if n := loads.Load(); n != maxReloads+1 {
			t.Errorf("loads = %d, want = %d", n, maxReloads+1)
		}
		if _, ok := m["k"]; ok {
			t.Error("a stale load was cached")
		}
	})

	t.Run("errors are not cached", func(t *testing.T) {
		c := NewCache(nil)
		m := map[string]string{}
		var loads atomic.Int32
		fetch := func(context.Context) (string, error) {
			loads.Add(1)
			return "", errors.New("not found")
		}
		for range 2 {
			if _, err := cached(ctx, c, m, &c.stats.Tenants, "k", fetch); err == nil {
				t.Error("lookup = nil error")
			}
		}
		if n := loads.Load(); n != 2 {
			t.Errorf("loads = %d, want = 2", n)
		}
	})
}

func TestCacheStats(t *testing.T) {
	ctx := t.Context()
	c := NewCache(nil)
	if _, err := cached(ctx, c, c.tenants, &c.stats.Tenants, "a", func(context.Context) (Tenant, error) { return Tenant{}, errors.New("down") }); err == nil {
		t.Fatal("failing load returned no error")
	}
	for range 2 {
		if _, err := cached(ctx, c, c.tenants, &c.stats.Tenants, "a", func(context.Context) (Tenant, error) { return Tenant{ID: "a"}, nil }); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cached(ctx, c, c.keys, &c.stats.SigningKeys, "a", func(context.Context) ([]SigningKey, error) { return nil, nil }); err != nil {
		t.Fatal(err)
	}
	st := c.Stats()
	want := EntryStats{Hits: 1, Misses: 2, Errors: 1, Entries: 1}
	if st.Tenants != want || st.SigningKeys.Misses != 1 || st.SigningKeys.Entries != 1 {
		t.Errorf("stats = %+v, want tenants = %+v", st, want)
	}
	c.Invalidate("a")
	c.Invalidate("")
	if st := c.Stats(); st.Invalidations != 1 || st.Clears != 1 || st.Tenants.Entries != 0 || st.SigningKeys.Entries != 0 {
		t.Errorf("stats after invalidation = %+v", st)
	}
}
