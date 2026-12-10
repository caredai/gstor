package storage_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/core/coretest"
	"github.com/caredai/gstor/libs/listing"
	"github.com/caredai/gstor/libs/naming"
	"github.com/caredai/gstor/libs/storage"
)

const tenant = "t1"

type env struct {
	store   *coretest.Store
	backend *coretest.Backend
	svc     *storage.Service
	ids     int
}

func newEnv(t *testing.T, policy coretest.Policy) *env {
	t.Helper()
	e := &env{store: coretest.NewStore(tenant, policy), backend: coretest.NewBackend()}
	e.svc = e.service(core.Scope{Principal: core.Principal{Role: core.RoleAuthenticated, Sub: "u1"}})
	return e
}

func (e *env) service(scope core.Scope, opts ...storage.Option) *storage.Service {
	features := core.Features{ObjectVersioning: true, LifecycleAPIAvailable: true}
	opts = append([]storage.Option{storage.WithIDs(func() string { e.ids++; return fmt.Sprintf("v%03d", e.ids) })}, opts...)
	return storage.New(e.store.Scoped(scope), e.backend, core.Tenant{ID: tenant, Features: features}, storage.Config{}, opts...)
}

func (e *env) bucket(t *testing.T, id string, status core.VersioningStatus) {
	t.Helper()
	if _, err := e.svc.CreateBucket(context.Background(), storage.CreateBucketRequest{Name: id, Versioning: status}); err != nil {
		t.Fatalf("CreateBucket(%s) error = %v", id, err)
	}
}

func (e *env) upload(t *testing.T, bucket, name, body string, upsert bool) core.Object {
	t.Helper()
	up, err := e.svc.Upload(context.Background(), storage.UploadRequest{
		BucketID: bucket, Name: name, Body: strings.NewReader(body), Size: int64(len(body)), Upsert: upsert, ContentType: "text/plain",
	})
	if err != nil {
		t.Fatalf("Upload(%s) error = %v", name, err)
	}
	return up.Object
}

// rows renders the bucket's rows as name@version with flags: * current,
// x delete marker.
func (e *env) rows(bucket string) string {
	var parts []string
	for _, o := range e.store.Objects() {
		if o.BucketID != bucket {
			continue
		}
		s := o.Name + "@" + o.Version
		if o.IsDeleteMarker {
			s = o.Name + "@marker"
		}
		if o.Current() {
			s += "*"
		}
		if o.IsDeleteMarker {
			s += "x"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, " ")
}

// jobs renders committed jobs compactly and forgets them.
func (e *env) jobs() string {
	var parts []string
	for _, j := range e.store.Jobs() {
		switch j := j.(type) {
		case core.WebhookJob:
			v := j.Version
			if strings.HasPrefix(v, "0000") {
				v = "marker"
			}
			parts = append(parts, fmt.Sprintf("%s(%s@%s %+d/%+d)", j.Event, j.Name, v, j.BytesChanged, j.ObjectsChanged))
		case core.ObjectDeleteJob:
			parts = append(parts, "rm("+j.Name+"@"+j.Version+")")
		default:
			parts = append(parts, j.Kind())
		}
	}
	return strings.Join(parts, " ")
}

func wantCode(t *testing.T, err error, code core.Code) {
	t.Helper()
	if got := core.CodeOf(err); err == nil || got != code {
		t.Fatalf("error = %v, want = %s", err, code)
	}
}

func TestBuckets(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, nil)
	size := int64(10)
	b, err := e.svc.CreateBucket(ctx, storage.CreateBucketRequest{Name: "docs", Public: true, FileSizeLimit: storage.SizeLimit{Bytes: &size}, AllowedMimeTypes: []string{"Image/PNG", "image/png"}})
	if err != nil {
		t.Fatalf("CreateBucket() error = %v", err)
	}
	if b.ID != "docs" || *b.FileSizeLimit != 10 || len(b.AllowedMimeTypes) != 1 || b.AllowedMimeTypes[0] != "image/png" {
		t.Errorf("CreateBucket() = %+v", b)
	}
	_, err = e.svc.CreateBucket(ctx, storage.CreateBucketRequest{Name: "docs"})
	wantCode(t, err, core.CodeBucketAlreadyExists)
	for _, name := range []string{" docs", "a/b", "x--table-s3"} {
		_, err = e.svc.CreateBucket(ctx, storage.CreateBucketRequest{Name: name})
		wantCode(t, err, core.CodeInvalidBucketName)
	}
	_, err = e.svc.CreateBucket(ctx, storage.CreateBucketRequest{Name: "big", FileSizeLimit: storage.SizeLimit{String: "1GB"}})
	wantCode(t, err, core.CodeEntityTooLarge)
	_, err = e.svc.CreateBucket(ctx, storage.CreateBucketRequest{Name: "bad", FileSizeLimit: storage.SizeLimit{String: "ten"}})
	wantCode(t, err, core.CodeInvalidRequest)
	// source: src/test/object-versioning-bucket-status.test.ts:37
	_, err = e.svc.CreateBucket(ctx, storage.CreateBucketRequest{Name: "suspended", Versioning: core.VersioningSuspended})
	wantCode(t, err, core.CodeInvalidParameter)

	_, err = e.svc.UpdateBucket(ctx, "docs", storage.UpdateBucketRequest{})
	wantCode(t, err, core.CodeInvalidRequest)
	private := false
	if _, err := e.svc.UpdateBucket(ctx, "docs", storage.UpdateBucketRequest{Public: &private, ClearFileSizeLimit: true}); err != nil {
		t.Fatalf("UpdateBucket() error = %v", err)
	}
	if got, want := e.jobs(), core.JobPurgeCache; got != want {
		t.Errorf("jobs = %q, want = %q", got, want)
	}
	enabled := core.VersioningEnabled
	if _, err := e.svc.UpdateBucket(ctx, "docs", storage.UpdateBucketRequest{Versioning: &enabled}); err != nil {
		t.Fatalf("UpdateBucket(versioning) error = %v", err)
	}
	if got, want := e.jobs(), core.JobLifecycleTenantWake; got != want {
		t.Errorf("jobs = %q, want = %q", got, want)
	}
	disabled := core.VersioningDisabled
	_, err = e.svc.UpdateBucket(ctx, "docs", storage.UpdateBucketRequest{Versioning: &disabled})
	wantCode(t, err, core.CodeIllegalVersioning)

	if _, err := e.svc.Upload(ctx, storage.UploadRequest{BucketID: "docs", Name: "a.png", Body: strings.NewReader(""), ContentType: "image/png"}); err != nil {
		t.Fatalf("Upload() error = %v", err)
	}
	wantCode(t, e.svc.DeleteBucket(ctx, "docs"), core.CodeBucketNotEmpty)
	wantCode(t, e.svc.DeleteBucket(ctx, "nope"), core.CodeNoSuchBucket)
	e.bucket(t, "empty", "")
	if err := e.svc.DeleteBucket(ctx, "empty"); err != nil {
		t.Fatalf("DeleteBucket() error = %v", err)
	}
	if err := e.svc.EmptyBucket(ctx, "docs"); err != nil {
		t.Fatalf("EmptyBucket() error = %v", err)
	}
	e.store.Jobs()
}

func TestVersioningFeatureGate(t *testing.T) {
	e := newEnv(t, nil)
	svc := storage.New(e.store.Scoped(core.Scope{}), e.backend, core.Tenant{ID: tenant}, storage.Config{})
	_, err := svc.CreateBucket(context.Background(), storage.CreateBucketRequest{Name: "v", Versioning: core.VersioningEnabled})
	wantCode(t, err, core.CodeFeatureNotEnabled)
	_, err = svc.GetLifecycle(context.Background(), "v")
	wantCode(t, err, core.CodeFeatureNotEnabled)
}

func TestUploadUnversioned(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, nil)
	e.bucket(t, "b", "")
	o := e.upload(t, "b", "a.txt", "hello", false)
	if o.Metadata.Size != 5 || o.Metadata.Mimetype != "text/plain" || o.Metadata.ETag == "" {
		t.Errorf("Upload() metadata = %+v", o.Metadata)
	}
	if got, want := e.jobs(), "ObjectCreated:Post(a.txt@v001 +5/+1)"; got != want {
		t.Errorf("jobs = %q, want = %q", got, want)
	}
	_, err := e.svc.Upload(ctx, storage.UploadRequest{BucketID: "b", Name: "a.txt", Body: strings.NewReader("x"), Size: 1})
	wantCode(t, err, core.CodeKeyAlreadyExists)
	if got, want := e.jobs(), ""; got != want {
		t.Errorf("jobs after conflict = %q, want = %q", got, want)
	}
	e.upload(t, "b", "a.txt", "hi", true)
	if got, want := e.rows("b"), "a.txt@v002*"; got != want {
		t.Errorf("rows = %q, want = %q", got, want)
	}
	if got, want := e.jobs(), "ObjectCreated:Put(a.txt@v002 -3/+0) rm(a.txt@v001)"; got != want {
		t.Errorf("jobs = %q, want = %q", got, want)
	}
	f, err := e.svc.FindObject(ctx, "b", "a.txt", "")
	if err != nil {
		t.Fatalf("FindObject() error = %v", err)
	}
	r, err := e.svc.Open(ctx, f, core.GetOptions{})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	data, _ := io.ReadAll(r.Body)
	if string(data) != "hi" {
		t.Errorf("Open() body = %q, want = %q", data, "hi")
	}
	_, err = e.svc.FindObject(ctx, "b", "missing", "")
	wantCode(t, err, core.CodeNoSuchKey)
	_, err = e.svc.FindObject(ctx, "b", "bad\x00key", "")
	wantCode(t, err, core.CodeInvalidKey)
}

func TestUploadLimits(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, nil)
	size := int64(4)
	if _, err := e.svc.CreateBucket(ctx, storage.CreateBucketRequest{Name: "b", FileSizeLimit: storage.SizeLimit{Bytes: &size}, AllowedMimeTypes: []string{"text/*"}}); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.Upload(ctx, storage.UploadRequest{BucketID: "b", Name: "a", Body: strings.NewReader("12345"), Size: 5, ContentType: "text/plain"})
	wantCode(t, err, core.CodeEntityTooLarge)
	_, err = e.svc.Upload(ctx, storage.UploadRequest{BucketID: "b", Name: "a", Body: strings.NewReader("12345"), Size: -1, ContentType: "text/plain"})
	wantCode(t, err, core.CodeEntityTooLarge)
	if got, want := e.backend.Keys(), 0; len(got) != want {
		t.Errorf("backend keys = %v, want none", got)
	}
	_, err = e.svc.Upload(ctx, storage.UploadRequest{BucketID: "b", Name: "a", Body: strings.NewReader("1"), Size: 1, ContentType: "image/png"})
	wantCode(t, err, core.CodeInvalidMimeType)
	_, err = e.svc.Upload(ctx, storage.UploadRequest{BucketID: "b", Name: "f/.emptyFolderPlaceholder", Body: strings.NewReader(""), Size: 0, ContentType: "image/png"})
	if err != nil {
		t.Errorf("Upload(placeholder) error = %v", err)
	}
	_, err = e.svc.Upload(ctx, storage.UploadRequest{BucketID: "nope", Name: "a", Body: strings.NewReader("1"), Size: 1})
	wantCode(t, err, core.CodeNoSuchBucket)
	_, err = e.svc.Upload(ctx, storage.UploadRequest{BucketID: "b", Name: "a", Body: strings.NewReader("1"), Size: 1, ContentType: "text/plain", ContentEncoding: "bogus encoding"})
	wantCode(t, err, core.CodeInvalidParameter)
	e.backend.FailPut = errors.New("disk full")
	_, err = e.svc.Upload(ctx, storage.UploadRequest{BucketID: "b", Name: "a", Body: strings.NewReader("1"), Size: 1, ContentType: "text/plain"})
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("Upload(failing backend) error = %v, want = disk full", err)
	}
}

// ownerOnly lets callers see and change only their own objects, and lists
// buckets freely.
func ownerOnly(scope core.Scope, a coretest.Action, b *core.Bucket, o *core.Object) bool {
	if b != nil {
		return true
	}
	return o.OwnerID == scope.Principal.Sub || o.IsDeleteMarker && a == coretest.Delete
}

func TestUploadPolicies(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, ownerOnly)
	e.bucket(t, "b", "")
	_, err := e.svc.Upload(ctx, storage.UploadRequest{BucketID: "b", Name: "a", OwnerID: "u2", Body: strings.NewReader("1"), Size: 1})
	wantCode(t, err, core.CodeAccessDenied)
	_, err = e.svc.Upload(ctx, storage.UploadRequest{BucketID: "b", Name: "a", OwnerID: "u1", Body: strings.NewReader("1"), Size: 1})
	if err != nil {
		t.Fatalf("Upload(own) error = %v", err)
	}
	other := e.service(core.Scope{Principal: core.Principal{Role: core.RoleAuthenticated, Sub: "u2"}})
	_, err = other.Upload(ctx, storage.UploadRequest{BucketID: "b", Name: "a", OwnerID: "u2", Upsert: true, Body: strings.NewReader("2"), Size: 1})
	wantCode(t, err, core.CodeAccessDenied)
	_, err = other.Delete(ctx, "b", storage.DeleteTarget{Name: "a"}, "u2")
	wantCode(t, err, core.CodeAccessDenied)
	_, err = other.FindObject(ctx, "b", "a", "")
	wantCode(t, err, core.CodeNoSuchKey)
}

func TestVersionedWritesAndDeletes(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, nil)
	e.bucket(t, "b", core.VersioningEnabled)
	e.upload(t, "b", "k", "one", true)
	e.upload(t, "b", "k", "two", true)
	if got, want := e.rows("b"), "k@v001 k@v002*"; got != want {
		t.Fatalf("rows = %q, want = %q", got, want)
	}
	e.store.Jobs()

	d, err := e.svc.Delete(ctx, "b", storage.DeleteTarget{Name: "k"}, "u1")
	if err != nil || !d.Marker {
		t.Fatalf("Delete() = %+v, %v, want marker", d, err)
	}
	if got, want := e.rows("b"), "k@v001 k@v002 k@marker*x"; got != want {
		t.Errorf("rows = %q, want = %q", got, want)
	}
	if got, want := e.jobs(), "ObjectRemoved:Delete(k@v002 +0/+0)"; got != want {
		t.Errorf("jobs = %q, want = %q", got, want)
	}
	_, err = e.svc.FindObject(ctx, "b", "k", "")
	wantCode(t, err, core.CodeNoSuchKey)

	// Deleting the marker by version promotes v002.
	if _, err := e.svc.Delete(ctx, "b", storage.DeleteTarget{Name: "k", Version: d.Object.Version}, "u1"); err != nil {
		t.Fatalf("Delete(marker) error = %v", err)
	}
	if got, want := e.rows("b"), "k@v001 k@v002*"; got != want {
		t.Errorf("rows = %q, want = %q", got, want)
	}
	if got, want := e.jobs(), "ObjectRemoved:Delete(k@marker +0/+0) ObjectPromoted:Delete(k@v002 +0/+0)"; got != want {
		t.Errorf("jobs = %q, want = %q", got, want)
	}
	// Deleting a noncurrent version frees its bytes.
	if _, err := e.svc.Delete(ctx, "b", storage.DeleteTarget{Name: "k", Version: "v001"}, "u1"); err != nil {
		t.Fatalf("Delete(v001) error = %v", err)
	}
	if got, want := e.jobs(), "ObjectRemoved:Delete(k@v001 -3/-1) rm(k@v001)"; got != want {
		t.Errorf("jobs = %q, want = %q", got, want)
	}
	_, err = e.svc.Delete(ctx, "b", storage.DeleteTarget{Name: "k", Version: "v999"}, "u1")
	wantCode(t, err, core.CodeNoSuchKey)
	// A missing key still gets a marker in a versioned bucket.
	d, err = e.svc.Delete(ctx, "b", storage.DeleteTarget{Name: "ghost"}, "u1")
	if err != nil || !d.Marker {
		t.Errorf("Delete(missing) = %+v, %v, want marker", d, err)
	}
}

func TestSuspendedReplacesNullVersion(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, nil)
	e.bucket(t, "b", core.VersioningEnabled)
	e.upload(t, "b", "k", "one", true)
	suspended := core.VersioningSuspended
	if _, err := e.svc.UpdateBucket(ctx, "b", storage.UpdateBucketRequest{Versioning: &suspended}); err != nil {
		t.Fatal(err)
	}
	e.upload(t, "b", "k", "two", true)
	e.upload(t, "b", "k", "three", true)
	if got, want := e.rows("b"), "k@v001 k@v003*"; got != want {
		t.Errorf("rows = %q, want = %q", got, want)
	}
	e.store.Jobs()
	if _, err := e.svc.Delete(ctx, "b", storage.DeleteTarget{Name: "k"}, "u1"); err != nil {
		t.Fatal(err)
	}
	if got, want := e.jobs(), "ObjectRemoved:Delete(k@v003 -5/-1) rm(k@v003)"; got != want {
		t.Errorf("jobs = %q, want = %q", got, want)
	}
}

func TestDeleteUnversioned(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, nil)
	e.bucket(t, "b", "")
	e.upload(t, "b", "a", "aa", false)
	e.upload(t, "b", "b", "bbb", false)
	e.store.Jobs()
	_, err := e.svc.Delete(ctx, "b", storage.DeleteTarget{Name: "zzz"}, "")
	wantCode(t, err, core.CodeNoSuchKey)
	res, err := e.svc.DeleteMany(ctx, "b", []storage.DeleteTarget{{Name: "a"}, {Name: "missing"}, {Name: "b"}}, "")
	if err != nil || len(res) != 2 {
		t.Fatalf("DeleteMany() = %v, %v, want 2 deleted", res, err)
	}
	if got, want := e.jobs(), "ObjectRemoved:Delete(a@v001 -2/-1) rm(a@v001) ObjectRemoved:Delete(b@v002 -3/-1) rm(b@v002)"; got != want {
		t.Errorf("jobs = %q, want = %q", got, want)
	}
	if got := e.rows("b"); got != "" {
		t.Errorf("rows = %q, want none", got)
	}
	// source: src/test/object.test.ts:2423
	many := make([]storage.DeleteTarget, core.DefaultDeleteObjectsLimit+1)
	for i := range many {
		many[i].Name = fmt.Sprintf("missing-%d", i)
	}
	if res, err := e.svc.DeleteMany(ctx, "b", many, ""); err != nil || len(res) != 0 {
		t.Errorf("DeleteMany(over the limit, no hard limits) = %v, %v, want nothing deleted", res, err)
	}
	hard := storage.New(e.store.Scoped(core.Scope{Principal: core.Principal{Role: core.RoleAuthenticated, Sub: "u1"}}), e.backend,
		core.Tenant{ID: tenant, Features: core.Features{ObjectVersioning: true}}, storage.Config{HardLimits: true})
	_, err = hard.DeleteMany(ctx, "b", many, "")
	wantCode(t, err, core.CodeInvalidRequest)
}

func TestCopy(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, nil)
	e.bucket(t, "b", "")
	e.bucket(t, "c", "")
	e.upload(t, "b", "src", "data", false)
	e.store.Jobs()
	ct := "application/json"
	res, err := e.svc.Copy(ctx, storage.CopyRequest{BucketID: "b", Name: "src", DestBucketID: "c", DestName: "dst", ContentType: &ct, UserMetadata: map[string]any{"k": "v"}})
	if err != nil {
		t.Fatalf("Copy() error = %v", err)
	}
	if md := res.Object.Metadata; md.Mimetype != ct || md.CacheControl != "" || md.Size != 4 {
		t.Errorf("Copy() metadata = %+v", md)
	}
	if got := res.Object.UserMetadata["k"]; got != "v" {
		t.Errorf("Copy() user metadata = %v", res.Object.UserMetadata)
	}
	data, ok := e.backend.Bytes(e.loc("c", "dst", res.Object.Version))
	if !ok || string(data) != "data" {
		t.Errorf("copied bytes = %q, %v", data, ok)
	}
	if got, want := e.jobs(), "ObjectCreated:Copy(dst@v002 +4/+1)"; got != want {
		t.Errorf("jobs = %q, want = %q", got, want)
	}
	_, err = e.svc.Copy(ctx, storage.CopyRequest{BucketID: "b", Name: "src", DestBucketID: "c", DestName: "dst", CopyMetadata: true})
	wantCode(t, err, core.CodeKeyAlreadyExists)
	_, err = e.svc.Copy(ctx, storage.CopyRequest{BucketID: "b", Name: "nope", DestBucketID: "c", DestName: "x"})
	wantCode(t, err, core.CodeNoSuchKey)
}

func TestMove(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, nil)
	e.bucket(t, "b", "")
	e.upload(t, "b", "a", "data", false)
	e.upload(t, "b", "taken", "x", false)
	e.store.Jobs()
	o, err := e.svc.Move(ctx, storage.MoveRequest{BucketID: "b", Name: "a", DestBucketID: "b", DestName: "z"})
	if err != nil {
		t.Fatalf("Move() error = %v", err)
	}
	if got, want := e.rows("b"), "taken@v002* z@v003*"; got != want {
		t.Errorf("rows = %q, want = %q", got, want)
	}
	if o.Name != "z" || o.Metadata.Size != 4 {
		t.Errorf("Move() = %+v", o)
	}
	if got, want := e.jobs(), "ObjectRemoved:Move(a@v001 -4/-1) ObjectCreated:Move(z@v003 +4/+1) rm(a@v001)"; got != want {
		t.Errorf("jobs = %q, want = %q", got, want)
	}
	_, err = e.svc.Move(ctx, storage.MoveRequest{BucketID: "b", Name: "z", DestBucketID: "b", DestName: "taken"})
	wantCode(t, err, core.CodeKeyAlreadyExists)
	if _, err := e.svc.Move(ctx, storage.MoveRequest{BucketID: "b", Name: "z", DestBucketID: "b", DestName: "z"}); err != nil {
		t.Errorf("Move(same path) error = %v", err)
	}
}

func TestMoveVersioned(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, nil)
	e.bucket(t, "b", core.VersioningEnabled)
	e.upload(t, "b", "a", "data", false)
	e.store.Jobs()
	if _, err := e.svc.Move(ctx, storage.MoveRequest{BucketID: "b", Name: "a", DestBucketID: "b", DestName: "z"}); err != nil {
		t.Fatalf("Move() error = %v", err)
	}
	if got, want := e.rows("b"), "a@v001 a@marker*x z@v002*"; got != want {
		t.Errorf("rows = %q, want = %q", got, want)
	}
	if got, want := e.jobs(), "ObjectRemoved:Move(a@v001 +0/+0) ObjectCreated:Move(z@v002 +4/+1)"; got != want {
		t.Errorf("jobs = %q, want = %q", got, want)
	}
	// Restoring a version in place keeps history.
	if _, err := e.svc.Move(ctx, storage.MoveRequest{BucketID: "b", Name: "a", Version: "v001", DestBucketID: "b", DestName: "a"}); err != nil {
		t.Fatalf("Move(restore) error = %v", err)
	}
	if got, want := e.rows("b"), "a@markerx a@v003* z@v002*"; got != want {
		t.Errorf("rows = %q, want = %q", got, want)
	}
}

func TestList(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, nil)
	e.bucket(t, "b", "")
	for _, n := range []string{"a/1", "a/2", "b", "c"} {
		e.upload(t, "b", n, "x", false)
	}
	page, err := e.svc.List(ctx, "b", listing.Request{Delimiter: "/", MaxKeys: 2})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	var got []string
	for _, f := range page.Folders {
		got = append(got, f.Folder)
	}
	for _, o := range page.Objects {
		got = append(got, o.Item.Name)
	}
	if strings.Join(got, ",") != "a/,b" || !page.HasNext {
		t.Errorf("List() = %v, next %v, want = [a/ b], next", got, page.HasNext)
	}
	page, err = e.svc.List(ctx, "b", listing.Request{Delimiter: "/", MaxKeys: 2, Token: page.NextToken})
	if err != nil || len(page.Objects) != 1 || page.Objects[0].Item.Name != "c" || page.HasNext {
		t.Errorf("List(page 2) = %+v, %v", page, err)
	}
	_, err = e.svc.List(ctx, "nope", listing.Request{})
	wantCode(t, err, core.CodeNoSuchBucket)
}

func TestLifecycle(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, nil)
	e.bucket(t, "b", core.VersioningEnabled)
	_, err := e.svc.GetLifecycle(ctx, "b")
	wantCode(t, err, core.CodeNoSuchLifecycleConfiguration)
}

func (e *env) loc(bucket, name, version string) naming.Location {
	return naming.Location{Tenant: tenant, Bucket: bucket, Key: name, Version: version}
}
