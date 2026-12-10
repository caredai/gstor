package app_test

// Ports of src/test/object-versioning-rls.test.ts: delete markers and
// final write authorization under owner-scoped RLS policies.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/naming"
	"github.com/caredai/gstor/libs/storage"
)

const sessionSub = "4a4b4c4d-0000-4000-8000-000000000000"

// createPolicy creates a policy on storage.objects for the test.
func (f *s3fix) createPolicy(t *testing.T, sql string) {
	t.Helper()
	name := "p_" + uid()
	if _, err := f.db.Exec(t.Context(), fmt.Sprintf(sql, fmt.Sprintf("%q", name))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.db.Exec(context.Background(), fmt.Sprintf(`DROP POLICY %q ON storage.objects`, name)) })
}

// owner returns the owner and marker flag of the current row of key.
func (f *s3fix) owner(t *testing.T, bucket, key string) (owner string, marker bool) {
	t.Helper()
	if err := f.db.QueryRow(t.Context(), `SELECT COALESCE(owner_id, ''), is_delete_marker FROM storage.objects
		WHERE bucket_id = $1 AND name = $2 AND archived_at IS NULL`, bucket, key).Scan(&owner, &marker); err != nil {
		t.Fatalf("current row of %s: %v", key, err)
	}
	return owner, marker
}

func TestVersionedMarkerOwners(t *testing.T) {
	f := newS3Fix(t)
	user := &client{t: t, base: f.base, token: jwt(t, map[string]any{"role": "authenticated", "sub": sessionSub})}
	s3c := f.session(t, "authenticated")
	setup := func(t *testing.T) string {
		b := f.versionedBucket(t, "rls")
		f.createPolicy(t, `CREATE POLICY %s ON storage.objects FOR ALL TO authenticated
			USING (bucket_id = '`+b+`' AND owner_id = current_setting('request.jwt.claim.sub', true))`)
		return b
	}
	upload := func(t *testing.T, b, key string) int {
		t.Helper()
		resp, _ := user.do(http.MethodPost, "/v1/objects/"+b+"/"+key, strings.NewReader("data"), map[string]string{"Content-Type": "text/plain"})
		return resp.StatusCode
	}

	// source: src/test/object-versioning-rls.test.ts:92
	t.Run("the owner deletes a key that does not exist yet", func(t *testing.T) {
		b := setup(t)
		if _, err := s3c.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: &b, Key: aws.String("missing.txt")}); err != nil {
			t.Fatal(err)
		}
		if owner, marker := f.owner(t, b, "missing.txt"); owner != sessionSub || !marker {
			t.Errorf("current row: owner %q, marker %v, want the caller's marker", owner, marker)
		}
	})

	// source: src/test/object-versioning-rls.test.ts:107
	t.Run("the owner bulk deletes keys that do not exist yet", func(t *testing.T) {
		b := setup(t)
		var out struct {
			Objects []struct {
				Name string `json:"name"`
			} `json:"objects"`
		}
		in := map[string]any{"objects": []map[string]any{{"name": "missing-a.txt"}, {"name": "missing-b.txt"}}}
		if code := user.json(http.MethodPost, "/v1/buckets/"+b+"/objects:delete", in, &out); code != http.StatusOK || len(out.Objects) != 2 {
			t.Fatalf("delete = %d %+v, want 200 with two objects", code, out)
		}
		for _, k := range []string{"missing-a.txt", "missing-b.txt"} {
			if owner, marker := f.owner(t, b, k); owner != sessionSub || !marker {
				t.Errorf("%s: owner %q, marker %v, want the caller's marker", k, owner, marker)
			}
		}
	})

	// source: src/test/object-versioning-rls.test.ts:128
	t.Run("the owner uploads again over their own marker", func(t *testing.T) {
		b := setup(t)
		if code := upload(t, b, "file.txt"); code != http.StatusOK {
			t.Fatalf("upload = %d", code)
		}
		if _, err := s3c.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: &b, Key: aws.String("file.txt")}); err != nil {
			t.Fatal(err)
		}
		if owner, marker := f.owner(t, b, "file.txt"); owner != sessionSub || !marker {
			t.Fatalf("after delete: owner %q, marker %v", owner, marker)
		}
		if code := upload(t, b, "file.txt"); code != http.StatusOK {
			t.Fatalf("upload over the marker = %d", code)
		}
		if owner, marker := f.owner(t, b, "file.txt"); owner != sessionSub || marker {
			t.Errorf("after upload: owner %q, marker %v", owner, marker)
		}
	})
}

// hookBackend runs a hook before the first Put or Copy.
type hookBackend struct {
	core.Backend
	mu     sync.Mutex
	onPut  func()
	onCopy func(src naming.Location)
	copies int
	nputs  int
}

// puts returns how many Puts ran.
func (h *hookBackend) puts() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.nputs
}

func (h *hookBackend) Put(ctx context.Context, loc naming.Location, body io.Reader, opts core.PutOptions) (core.ObjectMetadata, error) {
	h.mu.Lock()
	h.nputs++
	fn := h.onPut
	h.onPut = nil
	h.mu.Unlock()
	if fn != nil {
		fn()
	}
	return h.Backend.Put(ctx, loc, body, opts)
}

func (h *hookBackend) Copy(ctx context.Context, src, dst naming.Location, opts core.CopyOptions) (core.ObjectMetadata, error) {
	h.mu.Lock()
	h.copies++
	fn := h.onCopy
	h.onCopy = nil
	h.mu.Unlock()
	if fn != nil {
		fn(src)
	}
	return h.Backend.Copy(ctx, src, dst, opts)
}

func TestFinalWriteAuthorization(t *testing.T) {
	f := newS3Fix(t)
	env := f.app.Env()
	tn, err := env.Tenants.Tenant(t.Context(), f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	const alice, bob = "a11ce000-0000-4000-8000-000000000000", "b0b00000-0000-4000-8000-000000000000"
	admin := f.storage(t)
	caller := func(be core.Backend) *storage.Service {
		claims, _ := json.Marshal(map[string]any{"role": "authenticated", "sub": alice})
		db := tn.DB.Scoped(core.Scope{Principal: core.Principal{Role: "authenticated", Sub: alice, Claims: claims}})
		return storage.New(db, be, tn.Tenant, env.Storage)
	}
	for _, status := range []string{"DISABLED", "ENABLED", "SUSPENDED"} {
		t.Run(status, func(t *testing.T) {
			setup := func(t *testing.T) string {
				t.Helper()
				var b string
				if status == "DISABLED" {
					b = f.bucket(t, "auth", false)
				} else {
					b = f.versionedBucket(t, "auth")
					if status == "SUSPENDED" {
						f.setVersioning(t, b, "VERSIONING_SUSPENDED")
					}
				}
				f.createPolicy(t, `CREATE POLICY %s ON storage.objects FOR ALL USING (bucket_id = '`+b+`')`)
				f.createPolicy(t, `CREATE POLICY %s ON storage.objects AS RESTRICTIVE FOR ALL TO authenticated
					USING (bucket_id <> '`+b+`' OR owner_id = current_setting('request.jwt.claim.sub', true))`)
				return b
			}
			seed := func(t *testing.T, b, key, owner string, um map[string]any) string {
				t.Helper()
				up, err := admin.Upload(context.Background(), storage.UploadRequest{
					BucketID: b, Name: key, OwnerID: owner, Upsert: true,
					Body: strings.NewReader("fixture!"), ContentType: "text/plain", UserMetadata: um,
				})
				if err != nil {
					t.Fatalf("seed %s: %v", key, err)
				}
				return up.Object.Version
			}
			current := func(t *testing.T, b, key string) (version, owner string, ok bool) {
				t.Helper()
				err := f.db.QueryRow(t.Context(), `SELECT version, COALESCE(owner_id, '') FROM storage.objects
					WHERE bucket_id = $1 AND name = $2 AND archived_at IS NULL AND NOT is_delete_marker`, b, key).Scan(&version, &owner)
				return version, owner, err == nil
			}
			upload := func(svc *storage.Service, b string, upsert bool) error {
				_, err := svc.Upload(context.Background(), storage.UploadRequest{
					BucketID: b, Name: "target.txt", OwnerID: alice, Upsert: upsert,
					Body: strings.NewReader("fixture!"), ContentType: "text/plain",
				})
				return err
			}

			// source: src/test/object-versioning-rls.test.ts:272
			t.Run("an ordinary owner upload", func(t *testing.T) {
				b := setup(t)
				if err := upload(caller(env.Backend), b, true); err != nil {
					t.Fatal(err)
				}
				if _, owner, _ := current(t, b, "target.txt"); owner != alice {
					t.Errorf("owner = %q, want = alice", owner)
				}
			})

			// source: src/test/object-versioning-rls.test.ts:277
			for _, kind := range []string{"upload", "copy"} {
				t.Run("an upsert "+kind+" loses to another owner's write during the transfer", func(t *testing.T) {
					b := setup(t)
					hb := &hookBackend{Backend: env.Backend}
					var replacement string
					hook := func() { replacement = seed(t, b, "target.txt", bob, nil) }
					var err error
					if kind == "upload" {
						hb.onPut = hook
						err = upload(caller(hb), b, true)
					} else {
						seed(t, b, "source.txt", alice, nil)
						hb.onCopy = func(naming.Location) { hook() }
						_, err = caller(hb).Copy(context.Background(), storage.CopyRequest{BucketID: b, Name: "source.txt", DestBucketID: b, DestName: "target.txt", OwnerID: alice, Upsert: true})
					}
					if core.CodeOf(err) != core.CodeAccessDenied {
						t.Errorf("error = %v, want = AccessDenied", err)
					}
					if v, owner, _ := current(t, b, "target.txt"); owner != bob || v != replacement {
						t.Errorf("target = %s by %q, want bob's %s", v, owner, replacement)
					}
				})
			}

			// source: src/test/object-versioning-rls.test.ts:315
			t.Run("a move of a source replaced by another owner during a retry", func(t *testing.T) {
				b := setup(t)
				seed(t, b, "source.txt", alice, nil)
				hb := &hookBackend{Backend: env.Backend}
				var replacement string
				hb.onCopy = func(src naming.Location) {
					replacement = seed(t, b, "source.txt", bob, nil)
					if _, err := env.Backend.Delete(context.Background(), src); err != nil {
						t.Error(err)
					}
				}
				_, err := caller(hb).Move(context.Background(), storage.MoveRequest{BucketID: b, Name: "source.txt", DestBucketID: b, DestName: "target.txt", OwnerID: alice})
				want := core.CodeAccessDenied
				if status == "DISABLED" {
					want = core.CodeNoSuchKey
				}
				if core.CodeOf(err) != want {
					t.Errorf("error = %v, want = %s", err, want)
				}
				if hb.copies != 2 {
					t.Errorf("copies = %d, want = 2", hb.copies)
				}
				if v, owner, _ := current(t, b, "source.txt"); owner != bob || v != replacement {
					t.Errorf("source = %s by %q, want bob's %s", v, owner, replacement)
				}
				if _, _, ok := current(t, b, "target.txt"); ok {
					t.Error("target exists, want none")
				}
			})

			// source: src/test/object-versioning-rls.test.ts:342
			t.Run("refreshed copy metadata meets the destination policy", func(t *testing.T) {
				b := setup(t)
				seed(t, b, "source.txt", alice, map[string]any{"allowed": true})
				f.createPolicy(t, `CREATE POLICY %s ON storage.objects AS RESTRICTIVE FOR INSERT TO authenticated
					WITH CHECK (name <> 'target.txt' OR user_metadata->>'allowed' = 'true')`)
				hb := &hookBackend{Backend: env.Backend}
				hb.onCopy = func(src naming.Location) {
					seed(t, b, "source.txt", alice, map[string]any{"allowed": false})
					if _, err := env.Backend.Delete(context.Background(), src); err != nil {
						t.Error(err)
					}
				}
				_, err := caller(hb).Copy(context.Background(), storage.CopyRequest{BucketID: b, Name: "source.txt", DestBucketID: b, DestName: "target.txt", OwnerID: alice, CopyMetadata: true})
				if core.CodeOf(err) != core.CodeAccessDenied {
					t.Errorf("error = %v, want = AccessDenied", err)
				}
				if hb.copies != 2 {
					t.Errorf("copies = %d, want = 2", hb.copies)
				}
				if _, _, ok := current(t, b, "target.txt"); ok {
					t.Error("target exists, want none")
				}
			})

			// source: src/test/object-versioning-rls.test.ts:375
			t.Run("the uploaded size meets the metadata policy", func(t *testing.T) {
				b := setup(t)
				f.createPolicy(t, `CREATE POLICY %s ON storage.objects AS RESTRICTIVE FOR INSERT TO authenticated
					WITH CHECK (coalesce((metadata->>'size')::bigint, 0) <= 5)`)
				if err := upload(caller(env.Backend), b, false); core.CodeOf(err) != core.CodeAccessDenied {
					t.Errorf("error = %v, want = AccessDenied", err)
				}
				if _, _, ok := current(t, b, "target.txt"); ok {
					t.Error("target exists, want none")
				}
			})
		})
	}
}
