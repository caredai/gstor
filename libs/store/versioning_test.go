package store_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caredai/gstor/libs/core"
)

// row is the versioning state of one storage.objects row.
type row struct {
	Version   string
	Current   bool
	Marker    bool
	Versioned bool
	Size      int64
}

// rowsOf returns the rows of a key in creation order.
func (e *env) rowsOf(t *testing.T, bucket, name string) []row {
	t.Helper()
	rs, err := e.pool.Query(t.Context(), `SELECT version, archived_at IS NULL, is_delete_marker, is_versioned,
			COALESCE((metadata->>'size')::bigint, 0)
		FROM storage.objects WHERE bucket_id = $1 AND name = $2 ORDER BY created_at, version`, bucket, name)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var out []row
	for rs.Next() {
		var r row
		if err := rs.Scan(&r.Version, &r.Current, &r.Marker, &r.Versioned, &r.Size); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// versioned writes version of a key of size bytes in its own transaction,
// under the bucket's current versioning status.
func (e *env) versioned(t *testing.T, bucket, name, version string, size int64) core.Written {
	t.Helper()
	var res core.Written
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		b, err := tx.FindBucket(ctx, bucket, core.LockShare)
		if err != nil {
			return err
		}
		w := write(bucket, name, "")
		w.Version, w.Metadata.Size = version, size
		res, err = tx.WriteObject(ctx, w, b.Versioning)
		return err
	})
	return res
}

// deleteKey deletes a key without a version under the bucket's status.
func (e *env) deleteKey(t *testing.T, bucket string, names ...string) []core.DeletedRow {
	t.Helper()
	var res []core.DeletedRow
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		b, err := tx.FindBucket(ctx, bucket, core.LockShare)
		if err != nil {
			return err
		}
		res, err = tx.DeleteCurrent(ctx, bucket, names, core.DeleteOptions{Status: b.Versioning})
		return err
	})
	return res
}

func (e *env) setStatus(t *testing.T, bucket string, status core.VersioningStatus) {
	t.Helper()
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		_, _, err := tx.UpdateBucket(ctx, bucket, core.BucketUpdate{Versioning: &status})
		return err
	})
}

// waitBlocked waits until a backend of the database waits for a lock.
func (e *env) waitBlocked(t *testing.T) {
	t.Helper()
	for range 500 {
		var n int
		if err := e.pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no backend waits for a lock")
}

// hold runs fn in a service transaction that stays open until release is
// closed; ready is closed once fn returned.
func (e *env) hold(t *testing.T, fn func(ctx context.Context, tx core.Tx) error) (ready, release chan struct{}, done chan error) {
	t.Helper()
	ready, release, done = make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- e.db.Scoped(service).Service(context.Background(), func(ctx context.Context, tx core.Tx) error {
			if err := fn(ctx, tx); err != nil {
				close(ready)
				return err
			}
			close(ready)
			<-release
			return nil
		})
	}()
	<-ready
	return ready, release, done
}

func TestVersioningLocks(t *testing.T) {
	e := newEnv(t)
	e.bucket(t, "b", core.VersioningEnabled)
	writeHeld := func(name string) func(ctx context.Context, tx core.Tx) error {
		return func(ctx context.Context, tx core.Tx) error {
			if _, err := tx.FindBucket(ctx, "b", core.LockShare); err != nil {
				return err
			}
			if err := tx.LockObjects(ctx, []core.ObjectKey{{BucketID: "b", Name: name}}, time.Second); err != nil {
				return err
			}
			_, err := tx.WriteObject(ctx, write("b", name, ""), core.VersioningEnabled)
			return err
		}
	}

	// source: src/test/object-versioning-writes.test.ts:55
	t.Run("independent writes share the bucket", func(t *testing.T) {
		_, release, done := e.hold(t, writeHeld("first"))
		second := make(chan error, 1)
		go func() {
			second <- e.db.Scoped(service).Service(context.Background(), writeHeld("second"))
		}()
		select {
		case err := <-second:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(2 * time.Second):
			t.Error("an independent write waited for the bucket")
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})

	// source: src/test/object-versioning-writes.test.ts:99
	t.Run("a status transition waits for a write", func(t *testing.T) {
		_, release, done := e.hold(t, writeHeld("k"))
		transition := make(chan error, 1)
		go func() {
			status := core.VersioningSuspended
			transition <- e.db.Scoped(service).Service(context.Background(), func(ctx context.Context, tx core.Tx) error {
				_, _, err := tx.UpdateBucket(ctx, "b", core.BucketUpdate{Versioning: &status})
				return err
			})
		}()
		e.waitBlocked(t)
		select {
		case <-transition:
			t.Fatal("the transition did not wait for the write")
		default:
		}
		close(release)
		if err := errors.Join(<-done, <-transition); err != nil {
			t.Fatal(err)
		}
		e.must(t, func(ctx context.Context, tx core.Tx) error {
			b, err := tx.FindBucket(ctx, "b", core.LockNone)
			if err == nil && b.Versioning != core.VersioningSuspended {
				t.Errorf("status = %s, want = SUSPENDED", b.Versioning)
			}
			return err
		})
		e.setStatus(t, "b", core.VersioningEnabled)
	})

	// source: src/test/object-versioning-writes.test.ts:137
	t.Run("a move-style write does not deadlock with a write", func(t *testing.T) {
		_, release, done := e.hold(t, func(ctx context.Context, tx core.Tx) error {
			return tx.LockObjects(ctx, []core.ObjectKey{{BucketID: "b", Name: "moved"}}, time.Second)
		})
		move := make(chan error, 1)
		go func() {
			move <- e.db.Scoped(service).Service(context.Background(), func(ctx context.Context, tx core.Tx) error {
				if err := tx.LockObjects(ctx, []core.ObjectKey{{BucketID: "b", Name: "moved"}}, 5*time.Second); err != nil {
					return err
				}
				_, err := tx.FindBucket(ctx, "b", core.LockShare)
				return err
			})
		}()
		e.waitBlocked(t)
		close(release)
		for _, ch := range []chan error{done, move} {
			select {
			case err := <-ch:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the writes deadlocked")
			}
		}
	})
}

func TestVersionedRows(t *testing.T) {
	e := newEnv(t)
	const size = 1
	cur := func(v string, versioned bool) row {
		return row{Version: v, Current: true, Versioned: versioned, Size: size}
	}
	check := func(t *testing.T, bucket, name string, want ...row) {
		t.Helper()
		got := e.rowsOf(t, bucket, name)
		if len(got) != len(want) {
			t.Fatalf("rows = %+v, want = %+v", got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("row %d = %+v, want = %+v", i, got[i], want[i])
			}
		}
	}
	id := 0
	bucket := func(t *testing.T, status core.VersioningStatus) string {
		t.Helper()
		id++
		b := "b" + string(rune('a'+id))
		e.bucket(t, b, status)
		return b
	}
	v := func(n int) string { return "00000000-0000-4000-8000-00000000000" + string(rune('0'+n)) }

	// source: src/test/object-versioning-writes.test.ts:176
	t.Run("counts current, archived and marker rows", func(t *testing.T) {
		b := bucket(t, core.VersioningEnabled)
		e.versioned(t, b, "k", v(1), 4)
		e.versioned(t, b, "k", v(2), 4)
		e.deleteKey(t, b, "k")
		e.must(t, func(ctx context.Context, tx core.Tx) error {
			n, err := tx.CountObjects(ctx, b, 10)
			if err == nil && n != 3 {
				t.Errorf("CountObjects = %d, want = 3", n)
			}
			return err
		})
	})

	// source: src/test/object-versioning-writes.test.ts:248
	t.Run("DISABLED overwrites the row", func(t *testing.T) {
		b := bucket(t, core.VersioningDisabled)
		e.versioned(t, b, "k", v(1), size)
		e.versioned(t, b, "k", v(2), size)
		check(t, b, "k", cur(v(2), false))
	})

	// source: src/test/object-versioning-writes.test.ts:271, 301
	t.Run("ENABLED archives the old row", func(t *testing.T) {
		b := bucket(t, core.VersioningEnabled)
		first := e.versioned(t, b, "k", v(1), size)
		second := e.versioned(t, b, "k", v(2), size)
		check(t, b, "k", row{Version: v(1), Versioned: true, Size: size}, cur(v(2), true))
		if first.Object.ID == second.Object.ID {
			t.Errorf("both versions have row id %s", first.Object.ID)
		}
	})

	// source: src/test/object-versioning-writes.test.ts:326
	t.Run("SUSPENDED overwrites the null version", func(t *testing.T) {
		b := bucket(t, core.VersioningEnabled)
		e.setStatus(t, b, core.VersioningSuspended)
		e.versioned(t, b, "k", v(1), size)
		e.versioned(t, b, "k", v(2), size)
		check(t, b, "k", cur(v(2), false))
	})

	// source: src/test/object-versioning-writes.test.ts:354
	t.Run("ENABLED then SUSPENDED archives the enabled version", func(t *testing.T) {
		b := bucket(t, core.VersioningEnabled)
		e.versioned(t, b, "k", v(1), size)
		e.setStatus(t, b, core.VersioningSuspended)
		e.versioned(t, b, "k", v(2), size)
		check(t, b, "k", row{Version: v(1), Versioned: true, Size: size}, cur(v(2), false))
	})

	// source: src/test/object-versioning-writes.test.ts:386, 422
	t.Run("DISABLED, ENABLED then SUSPENDED reuses the null version", func(t *testing.T) {
		b := bucket(t, core.VersioningDisabled)
		e.versioned(t, b, "k", v(1), 100)
		e.setStatus(t, b, core.VersioningEnabled)
		e.versioned(t, b, "k", v(2), 200)
		e.setStatus(t, b, core.VersioningSuspended)
		res := e.versioned(t, b, "k", v(3), 300)
		got := e.rowsOf(t, b, "k")
		if len(got) != 2 || got[0].Version != v(2) || got[0].Current || got[1] != (row{Version: v(3), Current: true, Size: 300}) {
			t.Errorf("rows = %+v", got)
		}
		if res.Replaced == nil || res.Replaced.Version != v(1) || res.Replaced.Metadata == nil || res.Replaced.Metadata.Size != 100 {
			t.Errorf("replaced = %+v, want = the null version of size 100", res.Replaced)
		}
	})

	// source: src/test/object-versioning-writes.test.ts:454
	t.Run("DISABLED delete removes the row", func(t *testing.T) {
		b := bucket(t, core.VersioningDisabled)
		e.versioned(t, b, "k", v(1), size)
		if d := e.deleteKey(t, b, "k"); len(d) != 1 || d[0].Object.Version != v(1) {
			t.Errorf("deleted = %+v", d)
		}
		check(t, b, "k")
	})

	// source: src/test/object-versioning-writes.test.ts:469
	t.Run("ENABLED delete writes a marker", func(t *testing.T) {
		b := bucket(t, core.VersioningEnabled)
		e.versioned(t, b, "k", v(1), size)
		d := e.deleteKey(t, b, "k")
		if len(d) != 1 || !d[0].Marker() || !d[0].Object.IsVersioned || d[0].Object.Version == v(1) {
			t.Fatalf("deleted = %+v", d)
		}
		check(t, b, "k", row{Version: v(1), Versioned: true, Size: size}, row{Version: d[0].Object.Version, Current: true, Marker: true, Versioned: true})
		e.must(t, func(ctx context.Context, tx core.Tx) error {
			o, err := tx.FindObject(ctx, b, "k", core.FindObjectOptions{Version: v(1)})
			if err == nil && (o == nil || o.Version != v(1)) {
				t.Errorf("FindObject(v1) = %+v", o)
			}
			return err
		})
	})

	// source: src/test/object-versioning-writes.test.ts:497, 520
	t.Run("SUSPENDED delete overwrites the null version", func(t *testing.T) {
		b := bucket(t, core.VersioningEnabled)
		e.setStatus(t, b, core.VersioningSuspended)
		e.versioned(t, b, "k", v(1), 70)
		d := e.deleteKey(t, b, "k")
		if len(d) != 1 || !d[0].Marker() || d[0].Object.IsVersioned {
			t.Fatalf("deleted = %+v", d)
		}
		if d[0].Replaced == nil || d[0].Replaced.Version != v(1) || d[0].Replaced.Metadata == nil || d[0].Replaced.Metadata.Size != 70 {
			t.Errorf("replaced = %+v, want = v1 of size 70", d[0].Replaced)
		}
		check(t, b, "k", row{Version: d[0].Object.Version, Current: true, Marker: true})
	})

	// source: src/test/object-versioning-writes.test.ts:556
	t.Run("SUSPENDED delete reports the stale null version it reuses", func(t *testing.T) {
		b := bucket(t, core.VersioningEnabled)
		e.setStatus(t, b, core.VersioningSuspended)
		e.versioned(t, b, "k", v(1), 70)
		e.setStatus(t, b, core.VersioningEnabled)
		e.versioned(t, b, "k", v(2), 20)
		e.setStatus(t, b, core.VersioningSuspended)
		d := e.deleteKey(t, b, "k")
		if len(d) != 1 || d[0].Replaced == nil || d[0].Replaced.Version != v(1) || d[0].Replaced.Metadata.Size != 70 {
			t.Fatalf("deleted = %+v, want v1 of size 70 replaced", d)
		}
		got := e.rowsOf(t, b, "k")
		if len(got) != 2 || got[0] != (row{Version: v(2), Versioned: true, Size: 20}) || !got[1].Marker || !got[1].Current {
			t.Errorf("rows = %+v", got)
		}
	})

	// source: src/test/object-versioning-writes.test.ts:607
	for _, status := range []core.VersioningStatus{core.VersioningEnabled, core.VersioningSuspended} {
		t.Run(string(status)+" delete of an absent key writes a marker", func(t *testing.T) {
			b := bucket(t, core.VersioningEnabled)
			e.setStatus(t, b, status)
			d := e.deleteKey(t, b, "k")
			if len(d) != 1 || !d[0].Marker() || d[0].Replaced != nil || d[0].Object.IsVersioned != (status == core.VersioningEnabled) {
				t.Errorf("deleted = %+v", d)
			}
		})
	}
}

func TestConcurrentPromotion(t *testing.T) {
	e := newEnv(t)
	v := func(n int) string { return "00000000-0000-4000-8000-00000000000" + string(rune('0'+n)) }

	// source: src/test/object-versioning-writes.test.ts:647
	for _, mode := range []string{"single", "bulk"} {
		t.Run(mode, func(t *testing.T) {
			b := "b-" + mode
			e.bucket(t, b, core.VersioningEnabled)
			for n := 1; n <= 3; n++ {
				e.versioned(t, b, "k", v(n), 1)
			}
			// Hold v2, the first promotion candidate, and delete it before
			// releasing it.
			locked, release, held := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			go func() {
				held <- e.db.Scoped(service).Service(context.Background(), func(ctx context.Context, tx core.Tx) error {
					if _, err := tx.FindVersions(ctx, b, []core.ObjectTarget{{Name: "k", Version: v(2)}}, core.LockUpdate); err != nil {
						close(locked)
						return err
					}
					close(locked)
					<-release
					_, _, err := tx.DeleteVersions(ctx, b, []core.ObjectTarget{{Name: "k", Version: v(2)}}, true)
					return err
				})
			}()
			<-locked
			var wg sync.WaitGroup
			var promoted []core.Object
			var derr error
			wg.Go(func() {
				derr = e.db.Scoped(service).Service(context.Background(), func(ctx context.Context, tx core.Tx) error {
					targets := []core.ObjectTarget{{Name: "k", Version: v(3)}}
					if mode == "bulk" {
						targets = append(targets, core.ObjectTarget{Name: "other", Version: v(9)})
					}
					var err error
					_, promoted, err = tx.DeleteVersions(ctx, b, targets, false)
					return err
				})
			})
			e.waitBlocked(t)
			close(release)
			if err := <-held; err != nil {
				t.Fatal(err)
			}
			wg.Wait()
			if derr != nil {
				t.Fatal(derr)
			}
			if len(promoted) != 1 || promoted[0].Version != v(1) {
				t.Errorf("promoted = %+v, want = v1", promoted)
			}
			if got := e.rowsOf(t, b, "k"); len(got) != 1 || got[0].Version != v(1) || !got[0].Current {
				t.Errorf("rows = %+v, want = v1 current", got)
			}
		})
	}
}

func TestVersionedDeletes(t *testing.T) {
	e := newEnv(t)
	v := func(n int) string { return "00000000-0000-4000-8000-00000000000" + string(rune('0'+n)) }
	n := 0
	bucket := func(t *testing.T, status core.VersioningStatus) string {
		t.Helper()
		n++
		b := "d" + string(rune('a'+n))
		e.bucket(t, b, core.VersioningEnabled)
		if status != core.VersioningEnabled {
			e.setStatus(t, b, status)
		}
		return b
	}
	deleteVersion := func(t *testing.T, b, name, version string) (deleted, promoted []core.Object) {
		t.Helper()
		e.must(t, func(ctx context.Context, tx core.Tx) error {
			var err error
			deleted, promoted, err = tx.DeleteVersions(ctx, b, []core.ObjectTarget{{Name: name, Version: version}}, false)
			return err
		})
		return deleted, promoted
	}

	// source: src/test/object-versioning-writes.test.ts:1115, 1145
	t.Run("a version delete removes the row and promotes the newest left", func(t *testing.T) {
		b := bucket(t, core.VersioningEnabled)
		for i := 1; i <= 3; i++ {
			e.versioned(t, b, "k", v(i), 1)
		}
		if d, p := deleteVersion(t, b, "k", v(1)); len(d) != 1 || d[0].Version != v(1) || len(p) != 0 {
			t.Errorf("delete v1 = %+v, promoted %+v", d, p)
		}
		if d, p := deleteVersion(t, b, "k", v(3)); len(d) != 1 || len(p) != 1 || p[0].Version != v(2) {
			t.Errorf("delete v3 = %+v, promoted %+v, want v2", d, p)
		}
		if got := e.rowsOf(t, b, "k"); len(got) != 1 || got[0] != (row{Version: v(2), Current: true, Versioned: true, Size: 1}) {
			t.Errorf("rows = %+v", got)
		}
	})

	// source: src/test/object-versioning-writes.test.ts:1179
	t.Run("deleting a current marker promotes the content before it", func(t *testing.T) {
		b := bucket(t, core.VersioningEnabled)
		e.versioned(t, b, "k", v(1), 1)
		marker := e.deleteKey(t, b, "k")[0].Object
		if d, p := deleteVersion(t, b, "k", marker.Version); len(d) != 1 || len(p) != 1 || p[0].Version != v(1) || p[0].IsDeleteMarker {
			t.Errorf("delete marker = %+v, promoted %+v", d, p)
		}
	})

	// source: src/test/object-versioning-writes.test.ts:1085
	t.Run("ENABLED then SUSPENDED delete keeps the enabled version", func(t *testing.T) {
		b := bucket(t, core.VersioningEnabled)
		e.versioned(t, b, "k", v(1), 1)
		e.setStatus(t, b, core.VersioningSuspended)
		marker := e.deleteKey(t, b, "k")[0].Object
		if got := e.rowsOf(t, b, "k"); len(got) != 2 || got[0] != (row{Version: v(1), Versioned: true, Size: 1}) ||
			got[1] != (row{Version: marker.Version, Current: true, Marker: true}) {
			t.Errorf("rows = %+v", got)
		}
	})

	// source: src/test/object-versioning-writes.test.ts:1618, 1649
	for _, status := range []core.VersioningStatus{core.VersioningEnabled, core.VersioningSuspended} {
		t.Run(string(status)+" bulk delete writes a marker per key", func(t *testing.T) {
			b := bucket(t, status)
			e.versioned(t, b, "a", v(1), 1)
			e.versioned(t, b, "b", v(2), 1)
			d := e.deleteKey(t, b, "a", "b", "missing")
			if len(d) != 3 {
				t.Fatalf("deleted = %+v, want 3 markers", d)
			}
			for _, r := range d {
				if !r.Marker() || r.Object.IsVersioned != (status == core.VersioningEnabled) {
					t.Errorf("marker = %+v", r.Object)
				}
			}
			want := 2
			if status == core.VersioningSuspended {
				want = 1
			}
			for _, k := range []string{"a", "b"} {
				if got := e.rowsOf(t, b, k); len(got) != want {
					t.Errorf("rows of %s = %+v, want %d", k, got, want)
				}
			}
		})
	}

	// source: src/test/object-versioning-writes.test.ts:1681
	t.Run("bulk delete deduplicates names", func(t *testing.T) {
		b := bucket(t, core.VersioningEnabled)
		e.versioned(t, b, "k", v(1), 1)
		if d := e.deleteKey(t, b, "k", "k"); len(d) != 1 {
			t.Errorf("ENABLED deleted = %+v, want one marker", d)
		}
		e.setStatus(t, b, core.VersioningSuspended)
		if d := e.deleteKey(t, b, "k", "k"); len(d) != 1 {
			t.Errorf("SUSPENDED deleted = %+v, want one marker", d)
		}
		current := 0
		for _, r := range e.rowsOf(t, b, "k") {
			if r.Current {
				current++
			}
		}
		if current != 1 {
			t.Errorf("current rows = %d, want = 1", current)
		}
	})

	// source: src/test/object-versioning-writes.test.ts:867
	t.Run("concurrent deletes of an absent key serialize", func(t *testing.T) {
		b := bucket(t, core.VersioningEnabled)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range errs {
			wg.Go(func() {
				errs[i] = e.db.Scoped(service).Service(context.Background(), func(ctx context.Context, tx core.Tx) error {
					if err := tx.LockObjects(ctx, []core.ObjectKey{{BucketID: b, Name: "k"}}, 5*time.Second); err != nil {
						return err
					}
					_, err := tx.DeleteCurrent(ctx, b, []string{"k"}, core.DeleteOptions{Status: core.VersioningEnabled})
					return err
				})
			})
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
		got := e.rowsOf(t, b, "k")
		if len(got) != 2 || !got[0].Marker || !got[1].Marker || got[0].Current == got[1].Current {
			t.Errorf("rows = %+v, want two markers, one current", got)
		}
	})

	// source: src/test/object-versioning-writes.test.ts:1799, 1830
	for _, status := range []core.VersioningStatus{core.VersioningEnabled, core.VersioningSuspended} {
		t.Run(string(status)+" markers record the deleting principal", func(t *testing.T) {
			b := "owner-" + strings.ToLower(string(status))
			e.bucket(t, b, core.VersioningDisabled)
			w := write(b, "k", "first-owner")
			e.must(t, func(ctx context.Context, tx core.Tx) error {
				_, err := tx.WriteObject(ctx, w, core.VersioningDisabled)
				return err
			})
			e.setStatus(t, b, core.VersioningEnabled)
			if status == core.VersioningSuspended {
				e.setStatus(t, b, status)
			}
			e.must(t, func(ctx context.Context, tx core.Tx) error {
				d, err := tx.DeleteCurrent(ctx, b, []string{"k", "missing"}, core.DeleteOptions{Status: status, OwnerID: "deleter"})
				if err != nil {
					return err
				}
				if len(d) != 2 {
					t.Fatalf("deleted = %+v, want two markers", d)
				}
				cur, err := tx.FindCurrent(ctx, b, []string{"k", "missing"}, core.LockNone)
				for _, o := range cur {
					if !o.IsDeleteMarker || o.OwnerID != "deleter" {
						t.Errorf("marker of %s = %+v, want owner deleter", o.Name, o)
					}
				}
				if len(cur) != 2 {
					t.Errorf("FindCurrent = %+v, want both markers", cur)
				}
				return err
			})
		})
	}

	// source: src/test/object-versioning-writes.test.ts:1559
	t.Run("FindCurrent includes markers, FindObject hides them", func(t *testing.T) {
		b := bucket(t, core.VersioningEnabled)
		e.versioned(t, b, "k", v(1), 1)
		e.deleteKey(t, b, "k")
		e.must(t, func(ctx context.Context, tx core.Tx) error {
			cur, err := tx.FindCurrent(ctx, b, []string{"k"}, core.LockNone)
			if err != nil {
				return err
			}
			o, err := tx.FindObject(ctx, b, "k", core.FindObjectOptions{})
			if len(cur) != 1 || o != nil {
				t.Errorf("FindCurrent = %+v, FindObject = %+v", cur, o)
			}
			return err
		})
	})

	// source: src/test/object-versioning-writes.test.ts:1582
	t.Run("owner updates change only the current version", func(t *testing.T) {
		b := bucket(t, core.VersioningEnabled)
		e.versioned(t, b, "k", v(1), 1)
		e.versioned(t, b, "k", v(2), 1)
		e.must(t, func(ctx context.Context, tx core.Tx) error {
			_, err := tx.UpdateObjectOwner(ctx, b, "k", "new-owner")
			return err
		})
		rs, err := e.pool.Query(t.Context(), `SELECT version, COALESCE(owner_id, '') FROM storage.objects WHERE bucket_id = $1 ORDER BY version`, b)
		if err != nil {
			t.Fatal(err)
		}
		owners := map[string]string{}
		for rs.Next() {
			var ver, owner string
			if err := rs.Scan(&ver, &owner); err != nil {
				t.Fatal(err)
			}
			owners[ver] = owner
		}
		rs.Close()
		if owners[v(1)] != "" || owners[v(2)] != "new-owner" {
			t.Errorf("owners = %v", owners)
		}
	})

	// source: src/test/object-versioning-writes.test.ts:1748
	t.Run("archives in write order when an older transaction writes last", func(t *testing.T) {
		b := bucket(t, core.VersioningEnabled)
		e.versioned(t, b, "k", v(1), 1)
		started, release, late := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		go func() {
			late <- e.db.Scoped(service).Service(context.Background(), func(ctx context.Context, tx core.Tx) error {
				if _, err := tx.FindBucket(ctx, b, core.LockNone); err != nil {
					close(started)
					return err
				}
				close(started)
				<-release
				w := write(b, "k", "")
				w.Version = v(3)
				_, err := tx.WriteObject(ctx, w, core.VersioningEnabled)
				return err
			})
		}()
		<-started
		time.Sleep(20 * time.Millisecond)
		e.versioned(t, b, "k", v(2), 1)
		close(release)
		if err := <-late; err != nil {
			t.Fatal(err)
		}
		var ordered bool
		if err := e.pool.QueryRow(t.Context(), `SELECT max(archived_at) FILTER (WHERE version = $2) > max(archived_at) FILTER (WHERE version = $3)
			FROM storage.objects WHERE bucket_id = $1 AND archived_at IS NOT NULL`, b, v(2), v(1)).Scan(&ordered); err != nil || !ordered {
			t.Errorf("v2 archived after v1 = %v, %v, want true", ordered, err)
		}
		if _, p := deleteVersion(t, b, "k", v(3)); len(p) != 1 || p[0].Version != v(2) {
			t.Errorf("promoted = %+v, want = v2", p)
		}
	})
}
