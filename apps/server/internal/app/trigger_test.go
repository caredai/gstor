package app_test

// Ports of src/test/object-write-denied-by-trigger.test.ts: a tenant's
// BEFORE trigger that skips (RETURN NULL), reverts (RETURN OLD) or
// redirects (renames) an object write is reported as AccessDenied, leaves
// the rows as they were and queues the deletion of bytes written for the
// rejected version.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/naming"
	"github.com/caredai/gstor/libs/storage"
)

const triggerRejected = "Object write was rejected by a database trigger"

type trigfix struct {
	*s3fix
	b    string
	hb   *hookBackend
	svc  *storage.Service
	user *storage.Service
}

func newTrigFix(t *testing.T) *trigfix {
	t.Helper()
	f := &trigfix{s3fix: newS3Fix(t)}
	env := f.app.Env()
	tn, err := env.Tenants.Tenant(t.Context(), f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	f.hb = &hookBackend{Backend: env.Backend}
	f.svc = storage.New(tn.Service(), f.hb, tn.Tenant, env.Storage)
	claims, _ := json.Marshal(map[string]any{"role": "authenticated", "sub": sessionSub})
	f.user = storage.New(tn.DB.Scoped(core.Scope{Principal: core.Principal{Role: "authenticated", Sub: sessionSub, Claims: claims}}),
		f.hb, tn.Tenant, env.Storage)
	f.b = f.bucket(t, "trigger-deny", false)
	return f
}

// trigger installs a trigger on storage.objects, scoped to the test's bucket,
// that runs action when condition holds.
func (f *trigfix) trigger(t *testing.T, event, condition, action string) {
	t.Helper()
	if action == "" {
		action = "RETURN NULL"
	}
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")
	name, fn := "deny_trg_"+suffix, "deny_fn_"+suffix
	row := "NEW"
	if event == "DELETE" {
		row = "OLD"
	}
	for _, q := range []string{
		fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				IF %s.bucket_id = '%s' AND (%s) THEN
					%s;
				END IF;
				RETURN %s;
			END
			$$`, fn, row, f.b, condition, action, row),
		fmt.Sprintf(`CREATE TRIGGER %s BEFORE %s ON storage.objects FOR EACH ROW EXECUTE FUNCTION %s()`, name, event, fn),
	} {
		if _, err := f.db.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = f.db.Exec(context.Background(), `DROP TRIGGER IF EXISTS `+name+` ON storage.objects`)
		_, _ = f.db.Exec(context.Background(), `DROP FUNCTION IF EXISTS `+fn+`()`)
	})
}

// exec runs SQL as the database owner.
func (f *trigfix) exec(t *testing.T, sql string) {
	t.Helper()
	if _, err := f.db.Exec(t.Context(), sql); err != nil {
		t.Fatal(err)
	}
}

// rows returns the rows of name in bucket b as version or version+"(archived)".
func (f *trigfix) rows(t *testing.T, b, name string) []string {
	t.Helper()
	rows, err := f.db.Query(t.Context(), `SELECT version, archived_at IS NOT NULL FROM storage.objects
		WHERE bucket_id = $1 AND name = $2 ORDER BY created_at, version`, b, name)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		var archived bool
		if err := rows.Scan(&v, &archived); err != nil {
			t.Fatal(err)
		}
		if archived {
			v += "(archived)"
		}
		out = append(out, v)
	}
	return out
}

// hasBytes reports whether the backend holds the bytes of name@version.
func (f *trigfix) hasBytes(t *testing.T, name, version string) bool {
	t.Helper()
	_, err := f.hb.Head(t.Context(), naming.Location{Tenant: f.tenant, Bucket: f.b, Key: name, Version: version})
	return err == nil
}

func (f *trigfix) upload(t *testing.T, name, body string, upsert bool) (string, error) {
	t.Helper()
	up, err := f.svc.Upload(context.Background(), storage.UploadRequest{
		BucketID: f.b, Name: name, Upsert: upsert, Body: strings.NewReader(body), Size: int64(len(body)), ContentType: "text/plain",
	})
	return up.Object.Version, err
}

func (f *trigfix) mustUpload(t *testing.T, name, body string, upsert bool) string {
	t.Helper()
	v, err := f.upload(t, name, body, upsert)
	if err != nil {
		t.Fatalf("upload %s: %v", name, err)
	}
	return v
}

// versioned turns versioning on for the test's bucket.
func (f *trigfix) versioned(t *testing.T, status string) {
	t.Helper()
	f.setVersioning(t, f.b, "VERSIONING_"+status)
}

// rejected checks that err is the trigger rejection.
func rejected(t *testing.T, what string, err error) {
	t.Helper()
	if e := core.AsError(err); e == nil || e.Code != core.CodeAccessDenied || e.Message != triggerRejected {
		t.Errorf("%s error = %v, want = AccessDenied %q", what, err, triggerRejected)
	}
}

// uncommitted returns the versions of name whose deletion is queued.
func (f *trigfix) uncommitted(t *testing.T, name string) []string {
	t.Helper()
	var out []string
	for _, j := range f.deleteJobs(t, f.b) {
		if n, v, ok := strings.Cut(j, "@"); ok && n == name {
			out = append(out, v)
		}
	}
	return out
}

// source: src/test/object-write-denied-by-trigger.test.ts:138
func TestTriggerDeniedUpload(t *testing.T) {
	t.Run("insert denied before any bytes", func(t *testing.T) {
		f := newTrigFix(t)
		f.trigger(t, "INSERT", "true", "")
		_, err := f.upload(t, "insert.txt", "hello", false)
		rejected(t, "upload", err)
		if r := f.rows(t, f.b, "insert.txt"); len(r) != 0 {
			t.Errorf("rows = %v, want none", r)
		}
		if f.hb.puts() != 0 {
			t.Errorf("bytes written = %d, want = 0", f.hb.puts())
		}
	})
	t.Run("only the final insert denied", func(t *testing.T) {
		f := newTrigFix(t)
		f.hb.onPut = func() { f.trigger(t, "INSERT", "true", "") }
		_, err := f.upload(t, "late.txt", "hello", false)
		rejected(t, "upload", err)
		if r := f.rows(t, f.b, "late.txt"); len(r) != 0 {
			t.Errorf("rows = %v, want none", r)
		}
		if got := f.uncommitted(t, "late.txt"); len(got) != 1 {
			t.Errorf("queued deletions = %v, want one", got)
		}
	})
	t.Run("key rewritten", func(t *testing.T) {
		f := newTrigFix(t)
		f.trigger(t, "INSERT", "true", "NEW.name := NEW.name || '-renamed'; RETURN NEW")
		_, err := f.upload(t, "rewritten.txt", "hello", false)
		rejected(t, "upload", err)
		if r := append(f.rows(t, f.b, "rewritten.txt"), f.rows(t, f.b, "rewritten.txt-renamed")...); len(r) != 0 {
			t.Errorf("rows = %v, want none", r)
		}
	})
}

// source: src/test/object-write-denied-by-trigger.test.ts:183
func TestTriggerDeniedUpsert(t *testing.T) {
	t.Run("new object", func(t *testing.T) {
		f := newTrigFix(t)
		f.trigger(t, "INSERT", "true", "")
		_, err := f.upload(t, "upsert.txt", "hello", true)
		rejected(t, "upsert", err)
		if r := f.rows(t, f.b, "upsert.txt"); len(r) != 0 || f.hb.puts() != 0 {
			t.Errorf("rows = %v, bytes written = %d, want none", r, f.hb.puts())
		}
	})
	for _, action := range []string{"", "RETURN OLD"} {
		t.Run("overwrite denied: "+action, func(t *testing.T) {
			f := newTrigFix(t)
			orig := f.mustUpload(t, "o.txt", "original", false)
			f.trigger(t, "UPDATE", "true", action)
			_, err := f.upload(t, "o.txt", "replacement", true)
			rejected(t, "upsert", err)
			if r := f.rows(t, f.b, "o.txt"); !slices.Equal(r, []string{orig}) || !f.hasBytes(t, "o.txt", orig) {
				t.Errorf("rows = %v, want = [%s] with its bytes", r, orig)
			}
		})
	}
	t.Run("only the final overwrite denied", func(t *testing.T) {
		f := newTrigFix(t)
		orig := f.mustUpload(t, "o.txt", "original", false)
		f.hb.onPut = func() { f.trigger(t, "UPDATE", "true", "") }
		_, err := f.upload(t, "o.txt", "replacement", true)
		rejected(t, "upsert", err)
		if r := f.rows(t, f.b, "o.txt"); !slices.Equal(r, []string{orig}) || !f.hasBytes(t, "o.txt", orig) {
			t.Errorf("rows = %v, want = [%s] with its bytes", r, orig)
		}
		if got := f.uncommitted(t, "o.txt"); len(got) != 1 || got[0] == orig {
			t.Errorf("queued deletions = %v, want the new version", got)
		}
	})
}

// source: src/test/object-write-denied-by-trigger.test.ts:245
func TestTriggerDeniedCopyMove(t *testing.T) {
	t.Run("copy denied by the probe", func(t *testing.T) {
		f := newTrigFix(t)
		src := f.mustUpload(t, "src.txt", "source", false)
		f.trigger(t, "INSERT", "NEW.name = 'dst.txt'", "")
		_, err := f.svc.Copy(t.Context(), storage.CopyRequest{BucketID: f.b, Name: "src.txt", DestBucketID: f.b, DestName: "dst.txt", CopyMetadata: true})
		rejected(t, "copy", err)
		if r := f.rows(t, f.b, "dst.txt"); len(r) != 0 || f.hb.copies != 0 {
			t.Errorf("rows = %v, copies = %d, want none", r, f.hb.copies)
		}
		if len(f.uncommitted(t, "dst.txt")) != 0 || !f.hasBytes(t, "src.txt", src) {
			t.Error("the source bytes are gone or a deletion was queued")
		}
	})
	t.Run("only the final copy write denied", func(t *testing.T) {
		f := newTrigFix(t)
		src := f.mustUpload(t, "src.txt", "source", false)
		f.hb.onCopy = func(naming.Location) { f.trigger(t, "INSERT", "NEW.name = 'dst.txt'", "") }
		_, err := f.svc.Copy(t.Context(), storage.CopyRequest{BucketID: f.b, Name: "src.txt", DestBucketID: f.b, DestName: "dst.txt", CopyMetadata: true})
		rejected(t, "copy", err)
		if r := f.rows(t, f.b, "dst.txt"); len(r) != 0 {
			t.Errorf("rows = %v, want none", r)
		}
		if got := f.uncommitted(t, "dst.txt"); len(got) != 1 || got[0] == src {
			t.Errorf("queued deletions = %v, want the copied version", got)
		}
		if !f.hasBytes(t, "src.txt", src) {
			t.Error("the source bytes are gone")
		}
	})
	t.Run("versioned move denied by the probe", func(t *testing.T) {
		f := newTrigFix(t)
		f.versioned(t, "ENABLED")
		src := f.mustUpload(t, "src.txt", "source", false)
		f.trigger(t, "INSERT", "NEW.name = 'dst.txt'", "")
		_, err := f.svc.Move(t.Context(), storage.MoveRequest{BucketID: f.b, Name: "src.txt", DestBucketID: f.b, DestName: "dst.txt"})
		rejected(t, "move", err)
		if r := f.rows(t, f.b, "dst.txt"); len(r) != 0 {
			t.Errorf("destination rows = %v, want none", r)
		}
		if r := f.rows(t, f.b, "src.txt"); !slices.Equal(r, []string{src}) || !f.hasBytes(t, "src.txt", src) || len(f.uncommitted(t, "dst.txt")) != 0 {
			t.Errorf("source rows = %v, want = [%s] with its bytes and no queued deletion", r, src)
		}
	})
}

// source: src/test/object-write-denied-by-trigger.test.ts:330
func TestTriggerDeniedUnversionedMove(t *testing.T) {
	move := func(f *trigfix, svc *storage.Service, src, dst string) error {
		_, err := svc.Move(context.Background(), storage.MoveRequest{BucketID: f.b, Name: src, DestBucketID: f.b, DestName: dst})
		return err
	}
	for _, tc := range []struct{ name, action, suffix string }{
		{"skipped", "", ""},
		{"returns the old row", "RETURN OLD", ""},
		{"renames the destination", "NEW.name := NEW.name || '-renamed'; RETURN NEW", "-renamed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTrigFix(t)
			src := f.mustUpload(t, "src.txt", "source", false)
			f.trigger(t, "UPDATE", "NEW.name = 'dst.txt'", tc.action)
			rejected(t, "move", move(f, f.svc, "src.txt", "dst.txt"))
			if r := append(f.rows(t, f.b, "dst.txt"), f.rows(t, f.b, "dst.txt"+tc.suffix)...); len(r) != 0 {
				t.Errorf("destination rows = %v, want none", r)
			}
			if r := f.rows(t, f.b, "src.txt"); !slices.Equal(r, []string{src}) || !f.hasBytes(t, "src.txt", src) {
				t.Errorf("source rows = %v, want = [%s] with its bytes", r, src)
			}
		})
	}
	t.Run("missing source", func(t *testing.T) {
		f := newTrigFix(t)
		f.trigger(t, "UPDATE", "true", "")
		if err := move(f, f.svc, "missing.txt", "dst.txt"); core.CodeOf(err) != core.CodeNoSuchKey {
			t.Errorf("error = %v, want = NoSuchKey", err)
		}
	})
	t.Run("only the final write denied", func(t *testing.T) {
		f := newTrigFix(t)
		src := f.mustUpload(t, "src.txt", "source", false)
		f.hb.onCopy = func(naming.Location) { f.trigger(t, "UPDATE", "NEW.name = 'dst.txt'", "") }
		rejected(t, "move", move(f, f.svc, "src.txt", "dst.txt"))
		if r := f.rows(t, f.b, "src.txt"); !slices.Equal(r, []string{src}) || !f.hasBytes(t, "src.txt", src) || len(f.rows(t, f.b, "dst.txt")) != 0 {
			t.Errorf("source rows = %v, want = [%s] with its bytes and no destination", r, src)
		}
	})
	// source: src/test/object-write-denied-by-trigger.test.ts:390
	t.Run("side effects of the skipped update roll back", func(t *testing.T) {
		f := newTrigFix(t)
		src := f.mustUpload(t, "src.txt", "source", false)
		table := "trigger_side_effect_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		f.exec(t, `CREATE TABLE `+table+` (id int)`)
		f.exec(t, `GRANT ALL ON `+table+` TO PUBLIC`)
		f.trigger(t, "UPDATE", "true", "INSERT INTO "+table+" VALUES (1); RETURN NULL")
		rejected(t, "move", move(f, f.svc, "src.txt", "dst.txt"))
		var n int
		if err := f.db.QueryRow(t.Context(), `SELECT count(*) FROM `+table).Scan(&n); err != nil || n != 0 {
			t.Errorf("side effects = %d (%v), want = 0", n, err)
		}
		if r := f.rows(t, f.b, "src.txt"); !slices.Equal(r, []string{src}) {
			t.Errorf("source rows = %v, want = [%s]", r, src)
		}
	})
	// source: src/test/object-write-denied-by-trigger.test.ts:425
	t.Run("hidden source with a raising trigger", func(t *testing.T) {
		f := newTrigFix(t)
		f.mustUpload(t, "src.txt", "source", false)
		f.createPolicy(t, `CREATE POLICY %s ON storage.objects FOR SELECT TO authenticated USING (bucket_id = '`+f.b+`')`)
		f.trigger(t, "UPDATE", "true", "RAISE EXCEPTION 'blocked by tenant trigger'")
		_, err := f.user.Move(t.Context(), storage.MoveRequest{BucketID: f.b, Name: "src.txt", DestBucketID: f.b, DestName: "dst.txt", OwnerID: sessionSub})
		if core.CodeOf(err) != core.CodeNoSuchKey {
			t.Errorf("error = %v, want = NoSuchKey", err)
		}
		if r := f.rows(t, f.b, "dst.txt"); len(r) != 0 {
			t.Errorf("destination rows = %v, want none", r)
		}
	})
}

// source: src/test/object-write-denied-by-trigger.test.ts:571
func TestTriggerDeniedVersionedMoveDelete(t *testing.T) {
	f := newTrigFix(t)
	dst := f.versionedBucketID(t)
	src := f.mustUpload(t, "src.txt", "source", false)
	f.hb.onCopy = func(naming.Location) { f.trigger(t, "DELETE", "OLD.name = 'src.txt'", "") }
	_, err := f.svc.Move(t.Context(), storage.MoveRequest{BucketID: f.b, Name: "src.txt", DestBucketID: dst, DestName: "dst.txt"})
	rejected(t, "move", err)
	var n int
	if err := f.db.QueryRow(t.Context(), `SELECT count(*) FROM storage.objects WHERE bucket_id = $1`, dst).Scan(&n); err != nil || n != 0 {
		t.Errorf("destination rows = %d (%v), want = 0", n, err)
	}
	if r := f.rows(t, f.b, "src.txt"); !slices.Equal(r, []string{src}) || !f.hasBytes(t, "src.txt", src) {
		t.Errorf("source rows = %v, want = [%s] with its bytes", r, src)
	}
}

// versionedBucketID creates another bucket with versioning enabled.
func (f *trigfix) versionedBucketID(t *testing.T) string {
	t.Helper()
	return f.versionedBucket(t, "trigger-deny-dst")
}

// source: src/test/object-write-denied-by-trigger.test.ts:453
func TestTriggerDeniedPromotion(t *testing.T) {
	for _, action := range []string{"", "RETURN OLD", "NEW.name := NEW.name || '-renamed'; RETURN NEW"} {
		t.Run("action "+action, func(t *testing.T) {
			f := newTrigFix(t)
			f.versioned(t, "ENABLED")
			older := f.mustUpload(t, "p.txt", "first", false)
			current := f.mustUpload(t, "p.txt", "second", true)
			f.trigger(t, "UPDATE", "OLD.archived_at IS NOT NULL AND NEW.archived_at IS NULL", action)
			want := []string{older + "(archived)", current}
			_, err := f.svc.Delete(t.Context(), f.b, storage.DeleteTarget{Name: "p.txt", Version: current}, "")
			rejected(t, "delete", err)
			_, err = f.svc.DeleteMany(t.Context(), f.b, []storage.DeleteTarget{{Name: "p.txt", Version: current}}, "")
			rejected(t, "delete many", err)
			if r := f.rows(t, f.b, "p.txt"); !slices.Equal(r, want) || !f.hasBytes(t, "p.txt", current) {
				t.Errorf("rows = %v, want = %v with the current bytes", r, want)
			}
			if r := f.rows(t, f.b, "p.txt-renamed"); len(r) != 0 {
				t.Errorf("renamed rows = %v, want none", r)
			}
		})
	}
	t.Run("only version", func(t *testing.T) {
		f := newTrigFix(t)
		f.versioned(t, "ENABLED")
		v := f.mustUpload(t, "only.txt", "only", false)
		f.trigger(t, "UPDATE", "OLD.archived_at IS NOT NULL AND NEW.archived_at IS NULL", "")
		if _, err := f.svc.Delete(t.Context(), f.b, storage.DeleteTarget{Name: "only.txt", Version: v}, ""); err != nil {
			t.Fatal(err)
		}
		if r := f.rows(t, f.b, "only.txt"); len(r) != 0 {
			t.Errorf("rows = %v, want none", r)
		}
	})
}

// source: src/test/object-write-denied-by-trigger.test.ts:618
func TestTriggerDeniedDeleteMarkers(t *testing.T) {
	for _, action := range []string{"", "NEW.name := NEW.name || '-renamed'; RETURN NEW"} {
		for _, bulk := range []bool{false, true} {
			t.Run(fmt.Sprintf("bulk %v action %s", bulk, action), func(t *testing.T) {
				f := newTrigFix(t)
				f.versioned(t, "ENABLED")
				v := f.mustUpload(t, "m.txt", "original", false)
				f.trigger(t, "INSERT", "NEW.is_delete_marker", action)
				var err error
				if bulk {
					_, err = f.svc.DeleteMany(t.Context(), f.b, []storage.DeleteTarget{{Name: "m.txt"}}, "")
				} else {
					_, err = f.svc.Delete(t.Context(), f.b, storage.DeleteTarget{Name: "m.txt"}, "")
				}
				rejected(t, "delete", err)
				if r := f.rows(t, f.b, "m.txt"); !slices.Equal(r, []string{v}) || !f.hasBytes(t, "m.txt", v) {
					t.Errorf("rows = %v, want = [%s] with its bytes", r, v)
				}
				if r := f.rows(t, f.b, "m.txt-renamed"); len(r) != 0 {
					t.Errorf("renamed rows = %v, want none", r)
				}
			})
		}
	}
}

// source: src/test/object-write-denied-by-trigger.test.ts:692
func TestTriggerDeniedArchive(t *testing.T) {
	seed := func(t *testing.T, status string) (*trigfix, string) {
		f := newTrigFix(t)
		f.versioned(t, "ENABLED")
		v := f.mustUpload(t, "a.txt", "original", false)
		if status != "ENABLED" {
			f.versioned(t, status)
		}
		f.trigger(t, "UPDATE", "NEW.archived_at IS NOT NULL", "")
		return f, v
	}
	for _, status := range []string{"ENABLED", "SUSPENDED"} {
		t.Run("overwrite "+status, func(t *testing.T) {
			f, v := seed(t, status)
			_, err := f.upload(t, "a.txt", "replacement", true)
			rejected(t, "upsert", err)
			if r := f.rows(t, f.b, "a.txt"); !slices.Equal(r, []string{v}) || !f.hasBytes(t, "a.txt", v) {
				t.Errorf("rows = %v, want = [%s] with its bytes", r, v)
			}
			if got := f.uncommitted(t, "a.txt"); len(got) != 1 || got[0] == v {
				t.Errorf("queued deletions = %v, want the new version", got)
			}
		})
		t.Run("new key "+status, func(t *testing.T) {
			f, _ := seed(t, status)
			f.mustUpload(t, "new.txt", "fresh", false)
			if r := f.rows(t, f.b, "new.txt"); len(r) != 1 {
				t.Errorf("rows = %v, want one", r)
			}
		})
		for _, bulk := range []bool{false, true} {
			t.Run(fmt.Sprintf("delete %s bulk %v", status, bulk), func(t *testing.T) {
				f, v := seed(t, status)
				var err error
				if bulk {
					_, err = f.svc.DeleteMany(t.Context(), f.b, []storage.DeleteTarget{{Name: "a.txt"}}, "")
				} else {
					_, err = f.svc.Delete(t.Context(), f.b, storage.DeleteTarget{Name: "a.txt"}, "")
				}
				rejected(t, "delete", err)
				if r := f.rows(t, f.b, "a.txt"); !slices.Equal(r, []string{v}) || !f.hasBytes(t, "a.txt", v) {
					t.Errorf("rows = %v, want = [%s] with its bytes", r, v)
				}
			})
		}
	}
	t.Run("overwriting copy", func(t *testing.T) {
		f := newTrigFix(t)
		f.versioned(t, "ENABLED")
		src := f.mustUpload(t, "src.txt", "source", false)
		dst := f.mustUpload(t, "dst.txt", "existing", false)
		f.trigger(t, "UPDATE", "NEW.archived_at IS NOT NULL AND NEW.name = 'dst.txt'", "")
		_, err := f.svc.Copy(t.Context(), storage.CopyRequest{BucketID: f.b, Name: "src.txt", DestBucketID: f.b, DestName: "dst.txt", CopyMetadata: true, Upsert: true})
		rejected(t, "copy", err)
		if r := f.rows(t, f.b, "dst.txt"); !slices.Equal(r, []string{dst}) {
			t.Errorf("rows = %v, want = [%s]", r, dst)
		}
		if got := f.uncommitted(t, "dst.txt"); len(got) != 1 || got[0] == dst {
			t.Errorf("queued deletions = %v, want the copied version", got)
		}
		if !f.hasBytes(t, "src.txt", src) || !f.hasBytes(t, "dst.txt", dst) {
			t.Error("the source or destination bytes are gone")
		}
	})
	t.Run("bulk delete with one blocked archive", func(t *testing.T) {
		f := newTrigFix(t)
		f.versioned(t, "ENABLED")
		blocked := f.mustUpload(t, "blocked.txt", "one", false)
		allowed := f.mustUpload(t, "allowed.txt", "two", false)
		f.trigger(t, "UPDATE", "NEW.archived_at IS NOT NULL AND NEW.name = 'blocked.txt'", "")
		_, err := f.svc.DeleteMany(t.Context(), f.b, []storage.DeleteTarget{{Name: "allowed.txt"}, {Name: "blocked.txt"}}, "")
		rejected(t, "delete many", err)
		if r := f.rows(t, f.b, "blocked.txt"); !slices.Equal(r, []string{blocked}) {
			t.Errorf("blocked rows = %v, want = [%s]", r, blocked)
		}
		if r := f.rows(t, f.b, "allowed.txt"); !slices.Equal(r, []string{allowed}) {
			t.Errorf("allowed rows = %v, want = [%s]", r, allowed)
		}
	})
}
