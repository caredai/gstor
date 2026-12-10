package app_test

// Ports of the service-level cases of src/test/object-versioning-writes.test.ts:
// deletes in a versioned bucket through the storage service, on PostgreSQL,
// with the webhook jobs they leave in the outbox, which these tests never
// drain. Objects are written through S3.

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/storage"
)

// storage returns the storage service of the tenant as the service role.
func (f *s3fix) storage(t *testing.T) *storage.Service {
	t.Helper()
	env := f.app.Env()
	tn, err := env.Tenants.Tenant(t.Context(), f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	return storage.New(tn.Service(), env.Backend, tn.Tenant, env.Storage)
}

// current returns the version of the current row of bucket/key.
func (f *s3fix) current(t *testing.T, bucket, key string) string {
	t.Helper()
	var v string
	if err := f.db.QueryRow(t.Context(), `SELECT version FROM storage.objects
		WHERE bucket_id = $1 AND name = $2 AND archived_at IS NULL`, bucket, key).Scan(&v); err != nil {
		t.Fatalf("current version of %s: %v", key, err)
	}
	return v
}

// events returns the webhook jobs of bucket queued since the last call.
func (f *s3fix) events(t *testing.T, bucket string) []core.WebhookJob {
	t.Helper()
	rows, err := f.db.Query(t.Context(), `DELETE FROM storage.job_outbox
		WHERE kind = $1 AND payload->>'BucketID' = $2 RETURNING payload`, core.JobWebhook, bucket)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []core.WebhookJob
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var j core.WebhookJob
		if err := json.Unmarshal(raw, &j); err != nil {
			t.Fatal(err)
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// rendered renders webhook jobs as event(name@version bytes/objects
// [replaced size]), naming versions by names, sorted.
func rendered(js []core.WebhookJob, names map[string]string) []string {
	out := make([]string, len(js))
	for i, j := range js {
		v := j.Version
		if n, ok := names[v]; ok {
			v = n
		}
		s := string(j.Event) + "(" + j.Name + "@" + v + " " + strconv.FormatInt(j.BytesChanged, 10) + "/" + strconv.FormatInt(j.ObjectsChanged, 10)
		if j.Replaced != nil && j.Replaced.Metadata != nil {
			s += " replaced " + strconv.FormatInt(j.Replaced.Metadata.Size, 10)
		}
		out[i] = s + ")"
	}
	slices.Sort(out)
	return out
}

// keyLock holds the advisory lock of a key until the returned func is
// called.
func (f *s3fix) keyLock(t *testing.T, bucket, key string) func() {
	t.Helper()
	tx, err := f.db.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, bucket+"/"+key); err != nil {
		t.Fatal(err)
	}
	return func() { _ = tx.Rollback(context.Background()) }
}

// waitBlocked waits until a backend of the database waits for a lock.
func (f *s3fix) waitBlocked(t *testing.T) {
	t.Helper()
	for range 500 {
		var n int
		if err := f.db.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity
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

func (f *s3fix) setVersioning(t *testing.T, bucket, status string) {
	t.Helper()
	if code := f.svc.json(http.MethodPatch, "/v1/buckets/"+bucket+"?update_mask=versioning", map[string]any{"versioning": status}, nil); code != http.StatusOK {
		t.Fatalf("set versioning %s = %d", status, code)
	}
}

func TestVersionedDeleteEvents(t *testing.T) {
	f := newS3Fix(t)
	svc := f.storage(t)
	// put writes key and returns its version.
	put := func(t *testing.T, b, key string, size int) string {
		t.Helper()
		f.put(t, b, key, strings.Repeat("x", size))
		return f.current(t, b, key)
	}
	del := func(t *testing.T, b, key, version string) storage.Deleted {
		t.Helper()
		d, err := svc.Delete(t.Context(), b, storage.DeleteTarget{Name: key, Version: version}, "")
		if err != nil {
			t.Fatalf("Delete %s@%s: %v", key, version, err)
		}
		return d
	}
	delMany := func(t *testing.T, b string, targets ...storage.DeleteTarget) []storage.Deleted {
		t.Helper()
		d, err := svc.DeleteMany(t.Context(), b, targets, "")
		if err != nil {
			t.Fatalf("DeleteMany: %v", err)
		}
		return d
	}
	plain := func(names ...string) []storage.DeleteTarget {
		out := make([]storage.DeleteTarget, len(names))
		for i, n := range names {
			out[i] = storage.DeleteTarget{Name: n}
		}
		return out
	}
	// check compares the events of b, in any order, with want.
	check := func(t *testing.T, b string, names map[string]string, want ...string) {
		t.Helper()
		got := rendered(f.events(t, b), names)
		want = slices.Clone(want)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("events:\n got = %q\nwant = %q", got, want)
		}
	}
	rowsOf := func(t *testing.T, b, key string) (n, markers, current int) {
		t.Helper()
		if err := f.db.QueryRow(t.Context(), `SELECT count(*), count(*) FILTER (WHERE is_delete_marker),
			count(*) FILTER (WHERE archived_at IS NULL) FROM storage.objects WHERE bucket_id = $1 AND name = $2`,
			b, key).Scan(&n, &markers, &current); err != nil {
			t.Fatal(err)
		}
		return n, markers, current
	}

	// source: src/test/object-versioning-writes.test.ts:760
	t.Run("deleting a noncurrent version does not wait for the key lock", func(t *testing.T) {
		b := f.versionedBucket(t, "versioned")
		v1 := put(t, b, "k", 40)
		put(t, b, "k", 60)
		f.events(t, b)
		unlock := f.keyLock(t, b, "k")
		defer unlock()
		done := make(chan error, 1)
		go func() {
			_, err := svc.Delete(context.Background(), b, storage.DeleteTarget{Name: "k", Version: v1}, "")
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("the noncurrent delete waited for the key lock")
		}
		check(t, b, map[string]string{v1: "v1"}, "ObjectRemoved:Delete(k@v1 -40/-1)")
	})

	// source: src/test/object-versioning-writes.test.ts:814, 1215
	t.Run("deleting the current version waits for the key lock and promotes", func(t *testing.T) {
		b := f.versionedBucket(t, "versioned")
		v1 := put(t, b, "k", 40)
		v2 := put(t, b, "k", 60)
		f.events(t, b)
		unlock := f.keyLock(t, b, "k")
		done := make(chan error, 1)
		go func() {
			_, err := svc.Delete(context.Background(), b, storage.DeleteTarget{Name: "k", Version: v2}, "")
			done <- err
		}()
		f.waitBlocked(t)
		select {
		case <-done:
			t.Fatal("the current delete did not wait for the key lock")
		default:
		}
		unlock()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		check(t, b, map[string]string{v1: "v1", v2: "v2"},
			"ObjectRemoved:Delete(k@v2 -60/-1)", "ObjectPromoted:Delete(k@v1 0/0)")
		if got := f.current(t, b, "k"); got != v1 {
			t.Errorf("current = %s, want = v1", got)
		}
	})

	// source: src/test/object-versioning-writes.test.ts:1269
	t.Run("deleting a current marker frees nothing and promotes", func(t *testing.T) {
		b := f.versionedBucket(t, "versioned")
		v1 := put(t, b, "k", 1)
		marker := del(t, b, "k", "").Object.Version
		f.events(t, b)
		del(t, b, "k", marker)
		check(t, b, map[string]string{v1: "v1", marker: "marker"},
			"ObjectRemoved:Delete(k@marker 0/0)", "ObjectPromoted:Delete(k@v1 0/0)")
	})

	// source: src/test/object-versioning-writes.test.ts:1322, 1397
	t.Run("deleting the only version promotes nothing", func(t *testing.T) {
		b := f.versionedBucket(t, "versioned")
		va := put(t, b, "a", 1)
		vb := put(t, b, "b", 1)
		f.events(t, b)
		del(t, b, "a", va)
		delMany(t, b, storage.DeleteTarget{Name: "b", Version: vb})
		check(t, b, map[string]string{va: "va", vb: "vb"},
			"ObjectRemoved:Delete(a@va -1/-1)", "ObjectRemoved:Delete(b@vb -1/-1)")
	})

	// source: src/test/object-versioning-writes.test.ts:1345
	t.Run("a bulk version delete promotes", func(t *testing.T) {
		b := f.versionedBucket(t, "versioned")
		v1 := put(t, b, "k", 1)
		v2 := put(t, b, "k", 2)
		f.events(t, b)
		delMany(t, b, storage.DeleteTarget{Name: "k", Version: v2})
		check(t, b, map[string]string{v1: "v1", v2: "v2"},
			"ObjectRemoved:Delete(k@v2 -2/-1)", "ObjectPromoted:Delete(k@v1 0/0)")
	})

	// source: src/test/object-versioning-writes.test.ts:1501
	t.Run("a batch deleting every version of a key promotes nothing", func(t *testing.T) {
		b := f.versionedBucket(t, "versioned")
		v1 := put(t, b, "k", 1)
		v2 := put(t, b, "k", 2)
		f.events(t, b)
		delMany(t, b, storage.DeleteTarget{Name: "k", Version: v1}, storage.DeleteTarget{Name: "k", Version: v2})
		check(t, b, map[string]string{v1: "v1", v2: "v2"},
			"ObjectRemoved:Delete(k@v1 -1/-1)", "ObjectRemoved:Delete(k@v2 -2/-1)")
		if n, _, _ := rowsOf(t, b, "k"); n != 0 {
			t.Errorf("rows = %d, want = 0", n)
		}
	})

	// source: src/test/object-versioning-writes.test.ts:1451
	t.Run("a mixed batch reports each entry's bytes", func(t *testing.T) {
		b := f.versionedBucket(t, "versioned")
		vp := put(t, b, "plain", 5)
		vv := put(t, b, "versioned", 9)
		f.events(t, b)
		delMany(t, b, storage.DeleteTarget{Name: "plain"}, storage.DeleteTarget{Name: "versioned", Version: vv})
		check(t, b, map[string]string{vp: "vp", vv: "vv"},
			"ObjectRemoved:Delete(plain@vp 0/0)", "ObjectRemoved:Delete(versioned@vv -9/-1)")
	})

	// source: src/test/object-versioning-writes.test.ts:607, 885
	for _, st := range []string{"ENABLED", "SUSPENDED"} {
		t.Run(st+": markers for existing and missing keys free nothing", func(t *testing.T) {
			b := f.versionedBucket(t, "versioned")
			v1 := put(t, b, "k", 80)
			if st == "SUSPENDED" {
				// The enabled v1 is versioned: a suspended marker keeps it.
				f.setVersioning(t, b, "VERSIONING_SUSPENDED")
			}
			f.events(t, b)
			ds := delMany(t, b, plain("k", "missing")...)
			if len(ds) != 2 || !ds[0].Marker || !ds[1].Marker {
				t.Fatalf("deleted = %+v, want two markers", ds)
			}
			d := del(t, b, "absent", "")
			if !d.Marker {
				t.Errorf("absent key: got = %+v, want a marker", d)
			}
			names := map[string]string{v1: "v1", ds[1].Object.Version: "marker", d.Object.Version: "marker"}
			check(t, b, names, "ObjectRemoved:Delete(k@v1 0/0)", "ObjectRemoved:Delete(missing@marker 0/0)",
				"ObjectRemoved:Delete(absent@marker 0/0)")
		})
	}

	// source: src/test/object-versioning-writes.test.ts:520, 940
	for _, bulk := range []bool{false, true} {
		t.Run("SUSPENDED: a marker frees the null version it overwrites/bulk "+strconv.FormatBool(bulk), func(t *testing.T) {
			b := f.versionedBucket(t, "versioned")
			f.setVersioning(t, b, "VERSIONING_SUSPENDED")
			v1 := put(t, b, "k", 70)
			f.events(t, b)
			if bulk {
				delMany(t, b, plain("k")...)
			} else {
				del(t, b, "k", "")
			}
			check(t, b, map[string]string{v1: "v1"}, "ObjectRemoved:Delete(k@v1 -70/-1 replaced 70)")
			if n, markers, _ := rowsOf(t, b, "k"); n != 1 || markers != 1 {
				t.Errorf("rows = %d, markers = %d, want = 1, 1", n, markers)
			}
		})
	}

	// source: src/test/object-versioning-writes.test.ts:556, 977
	for _, bulk := range []bool{false, true} {
		t.Run("SUSPENDED: a marker reports the stale null version it reuses/bulk "+strconv.FormatBool(bulk), func(t *testing.T) {
			b := f.versionedBucket(t, "versioned")
			f.setVersioning(t, b, "VERSIONING_SUSPENDED")
			put(t, b, "k", 70)
			f.setVersioning(t, b, "VERSIONING_ENABLED")
			v2 := put(t, b, "k", 20)
			f.setVersioning(t, b, "VERSIONING_SUSPENDED")
			f.events(t, b)
			if bulk {
				delMany(t, b, plain("k")...)
			} else {
				del(t, b, "k", "")
			}
			// The event is about the hidden v2; the bytes freed are the
			// stale null version's.
			check(t, b, map[string]string{v2: "v2"}, "ObjectRemoved:Delete(k@v2 -70/-1 replaced 70)")
		})
	}

	// source: src/test/object-versioning-writes.test.ts:1420
	t.Run("DISABLED: a bulk delete frees the row's bytes", func(t *testing.T) {
		b := f.bucket(t, "plain", true)
		v1 := put(t, b, "k", 42)
		f.events(t, b)
		delMany(t, b, plain("k")...)
		check(t, b, map[string]string{v1: "v1"}, "ObjectRemoved:Delete(k@v1 -42/-1)")
	})

	// source: src/test/object-versioning-writes.test.ts:697
	for _, st := range []string{"ENABLED", "SUSPENDED"} {
		for _, bad := range []string{"", "bad{key}.txt"} {
			t.Run(st+": a missing invalid key gets no marker/"+bad, func(t *testing.T) {
				b := f.versionedBucket(t, "versioned")
				if st == "SUSPENDED" {
					f.setVersioning(t, b, "VERSIONING_SUSPENDED")
				}
				_, err := svc.Delete(t.Context(), b, storage.DeleteTarget{Name: bad}, "")
				if code := core.CodeOf(err); code != core.CodeNoSuchKey {
					t.Errorf("Delete: got = %v, want = NoSuchKey", err)
				}
				ds := delMany(t, b, plain(bad, "k")...)
				if len(ds) != 1 || ds[0].Object.Name != "k" {
					t.Errorf("deleted = %+v, want only k", ds)
				}
				if n, _, _ := rowsOf(t, b, bad); n != 0 {
					t.Errorf("rows of %q = %d, want = 0", bad, n)
				}
			})
		}
	}

	// source: src/test/object-versioning-writes.test.ts:724
	for _, st := range []string{"ENABLED", "SUSPENDED"} {
		for _, bulk := range []bool{false, true} {
			t.Run(st+": an existing invalid key is still deleted/bulk "+strconv.FormatBool(bulk), func(t *testing.T) {
				const bad = "bad{key}.txt"
				b := f.versionedBucket(t, "versioned")
				if _, err := f.db.Exec(t.Context(), `INSERT INTO storage.objects (bucket_id, name, version, metadata, is_versioned)
					VALUES ($1, $2, gen_random_uuid()::text, '{"size": 4}', true)`, b, bad); err != nil {
					t.Fatal(err)
				}
				if st == "SUSPENDED" {
					f.setVersioning(t, b, "VERSIONING_SUSPENDED")
				}
				if bulk {
					if ds := delMany(t, b, plain(bad)...); len(ds) != 1 || ds[0].Object.Name != bad {
						t.Errorf("deleted = %+v, want %q", ds, bad)
					}
				} else {
					del(t, b, bad, "")
				}
				if n, markers, current := rowsOf(t, b, bad); n != 2 || markers != 1 || current != 1 {
					t.Errorf("rows = %d, markers = %d, current = %d, want = 2, 1, 1", n, markers, current)
				}
			})
		}
	}

	// source: src/test/object-versioning-writes.test.ts:1028
	for _, st := range []string{"ENABLED", "SUSPENDED"} {
		t.Run(st+": a create-only upload recreates a key hidden by a marker", func(t *testing.T) {
			b := f.versionedBucket(t, "versioned")
			put(t, b, "k", 1)
			del(t, b, "k", "")
			if st == "SUSPENDED" {
				f.setVersioning(t, b, "VERSIONING_SUSPENDED")
			}
			if _, err := f.c.PutObject(t.Context(), &s3.PutObjectInput{
				Bucket: &b, Key: aws.String("k"), Body: strings.NewReader("data"), IfNoneMatch: aws.String("*"),
			}); err != nil {
				t.Fatalf("create-only PutObject: %v", err)
			}
			var marker, versioned bool
			if err := f.db.QueryRow(t.Context(), `SELECT is_delete_marker, is_versioned FROM storage.objects
				WHERE bucket_id = $1 AND name = 'k' AND archived_at IS NULL`, b).Scan(&marker, &versioned); err != nil {
				t.Fatal(err)
			}
			if marker || versioned != (st == "ENABLED") {
				t.Errorf("current row: marker %v, versioned %v", marker, versioned)
			}
		})
	}
}
