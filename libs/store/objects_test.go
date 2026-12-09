package store_test

import (
	"context"
	"testing"

	"github.com/caredai/gstor/libs/core"
)

func TestUnversionedWrites(t *testing.T) {
	e := newEnv(t)
	e.bucket(t, "b", core.VersioningDisabled)
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		first, err := tx.InsertObject(ctx, write("b", "k", "u1"))
		if err != nil {
			return err
		}
		if first.Metadata == nil || first.Metadata.ETag != `"e"` || first.OwnerID != "u1" || !first.Current() {
			t.Errorf("InsertObject = %+v", first)
		}
		_, err = tx.InsertObject(ctx, write("b", "k", "u1"))
		wantCode(t, err, core.CodeKeyAlreadyExists)
		_, err = tx.InsertObject(ctx, write("none", "k", "u1"))
		wantCode(t, err, core.CodeNoSuchBucket)

		w := write("b", "k", "u2")
		res, err := tx.WriteObject(ctx, w, core.VersioningDisabled)
		if err != nil {
			return err
		}
		if res.Replaced == nil || res.Replaced.Version != first.Version || res.Archived {
			t.Errorf("WriteObject replaced = %+v, archived = %v", res.Replaced, res.Archived)
		}
		if res.Object.ID != first.ID || res.Object.Version != w.Version || res.Object.OwnerID != "u2" {
			t.Errorf("WriteObject = %+v", res.Object)
		}

		up, err := tx.UpsertCurrent(ctx, write("b", "k", "u3"))
		if err != nil {
			return err
		}
		if up.OwnerID != "u3" {
			t.Errorf("UpsertCurrent owner = %q, want = u3", up.OwnerID)
		}
		o, err := tx.UpdateObjectOwner(ctx, "b", "k", "")
		if err != nil {
			return err
		}
		if o.OwnerID != "" {
			t.Errorf("UpdateObjectOwner owner = %q, want empty", o.OwnerID)
		}

		moved, err := tx.RenameObject(ctx, "b", "k", up.Version, write("b", "moved", "u1"))
		if err != nil {
			return err
		}
		if moved.Name != "moved" {
			t.Errorf("RenameObject = %+v", moved)
		}
		_, err = tx.RenameObject(ctx, "b", "k", up.Version, write("b", "x", ""))
		wantCode(t, err, core.CodeNoSuchKey)

		deleted, err := tx.DeleteCurrent(ctx, "b", []string{"moved", "missing"}, core.DeleteOptions{Status: core.VersioningDisabled})
		if err != nil {
			return err
		}
		if len(deleted) != 1 || deleted[0].Object.Name != "moved" {
			t.Errorf("DeleteCurrent = %+v", deleted)
		}
		return nil
	})
}

func TestVersionedWrites(t *testing.T) {
	e := newEnv(t)
	e.bucket(t, "b", core.VersioningEnabled)
	var v1, v2 core.Object
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		r1, err := tx.WriteObject(ctx, write("b", "k", "u1"), core.VersioningEnabled)
		if err != nil {
			return err
		}
		r2, err := tx.WriteObject(ctx, write("b", "k", "u1"), core.VersioningEnabled)
		if err != nil {
			return err
		}
		if r1.Archived || !r2.Archived || r2.Replaced != nil || !r2.Object.IsVersioned {
			t.Errorf("writes = %+v, %+v", r1, r2)
		}
		v1, v2 = r1.Object, r2.Object
		return nil
	})
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		cur, err := tx.FindObject(ctx, "b", "k", core.FindObjectOptions{})
		if err != nil || cur == nil || cur.Version != v2.Version {
			t.Fatalf("FindObject = %+v, %v, want version %s", cur, err, v2.Version)
		}
		old, err := tx.FindObject(ctx, "b", "k", core.FindObjectOptions{Version: v1.Version})
		if err != nil || old == nil || old.Current() {
			t.Fatalf("FindObject(v1) = %+v, %v, want an archived row", old, err)
		}
		vs, err := tx.FindVersions(ctx, "b", []core.ObjectTarget{{Name: "k", Version: v1.Version}, {Name: "k", Version: v1.Version}, {Name: "k", Version: "none"}}, core.LockUpdate)
		if err != nil || len(vs) != 1 {
			t.Fatalf("FindVersions = %+v, %v, want one row", vs, err)
		}

		// A delete writes a marker over the current version.
		deleted, err := tx.DeleteCurrent(ctx, "b", []string{"k"}, core.DeleteOptions{Status: core.VersioningEnabled, OwnerID: "u1"})
		if err != nil {
			return err
		}
		if len(deleted) != 1 || !deleted[0].Object.IsDeleteMarker || deleted[0].Object.Metadata != nil {
			t.Fatalf("DeleteCurrent = %+v", deleted)
		}
		marker := deleted[0].Object
		if o, err := tx.FindObject(ctx, "b", "k", core.FindObjectOptions{}); err != nil || o != nil {
			t.Errorf("FindObject after delete = %+v, %v, want nil", o, err)
		}
		if o, err := tx.FindObject(ctx, "b", "k", core.FindObjectOptions{IncludeDeleteMarkers: true}); err != nil || o == nil || o.Version != marker.Version {
			t.Errorf("FindObject with markers = %+v, %v, want the marker", o, err)
		}

		// Deleting the marker promotes the latest archived version.
		gone, promoted, err := tx.DeleteVersions(ctx, "b", []core.ObjectTarget{{Name: "k", Version: marker.Version}}, false)
		if err != nil {
			return err
		}
		if len(gone) != 1 || len(promoted) != 1 || promoted[0].Version != v2.Version || !promoted[0].Current() {
			t.Fatalf("DeleteVersions = %+v, promoted %+v, want v2 promoted", gone, promoted)
		}
		cur, err = tx.FindObject(ctx, "b", "k", core.FindObjectOptions{})
		if err != nil || cur == nil || cur.Version != v2.Version {
			t.Errorf("FindObject after promotion = %+v, %v", cur, err)
		}
		return nil
	})
}

func TestSuspendedWrites(t *testing.T) {
	e := newEnv(t)
	e.bucket(t, "b", core.VersioningEnabled)
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		versioned, err := tx.WriteObject(ctx, write("b", "k", ""), core.VersioningEnabled)
		if err != nil {
			return err
		}
		first, err := tx.WriteObject(ctx, write("b", "k", ""), core.VersioningSuspended)
		if err != nil {
			return err
		}
		if !first.Archived || first.Replaced != nil || first.Object.IsVersioned {
			t.Errorf("first null write = %+v", first)
		}
		second, err := tx.WriteObject(ctx, write("b", "k", ""), core.VersioningSuspended)
		if err != nil {
			return err
		}
		if second.Archived || second.Replaced == nil || second.Replaced.Version != first.Object.Version {
			t.Errorf("second null write = %+v, want the first null version replaced", second)
		}
		deleted, err := tx.DeleteCurrent(ctx, "b", []string{"k"}, core.DeleteOptions{Status: core.VersioningSuspended})
		if err != nil {
			return err
		}
		if len(deleted) != 1 || deleted[0].Replaced == nil || deleted[0].Object.IsVersioned || !deleted[0].Object.IsDeleteMarker {
			t.Errorf("suspended delete = %+v", deleted)
		}
		vs, err := tx.FindVersions(ctx, "b", []core.ObjectTarget{{Name: "k", Version: versioned.Object.Version}}, core.LockNone)
		if err != nil || len(vs) != 1 {
			t.Errorf("versioned row = %+v, %v, want kept", vs, err)
		}
		return nil
	})
}

func TestRowLevelSecurity(t *testing.T) {
	e := newEnv(t)
	e.bucket(t, "b", core.VersioningEnabled)
	if err := e.caller(t, user1, func(ctx context.Context, tx core.Tx) error {
		_, err := tx.InsertObject(ctx, write("b", "mine", "u1"))
		return err
	}); err != nil {
		t.Fatalf("insert own object: %v", err)
	}
	err := e.caller(t, user1, func(ctx context.Context, tx core.Tx) error {
		_, err := tx.InsertObject(ctx, write("b", "theirs", "u2"))
		return err
	})
	wantCode(t, err, core.CodeAccessDenied)

	if err := e.caller(t, user2, func(ctx context.Context, tx core.Tx) error {
		o, err := tx.FindObject(ctx, "b", "mine", core.FindObjectOptions{})
		if err != nil || o != nil {
			t.Errorf("FindObject of another's object = %+v, %v, want nil", o, err)
		}
		// The probe sees the caller's policies, and leaves nothing behind.
		return tx.Probe(ctx, func(ctx context.Context, caller, service core.Tx) error {
			if _, err := caller.InsertObject(ctx, write("b", "probe", "u2")); err != nil {
				return err
			}
			o, err := service.FindObject(ctx, "b", "mine", core.FindObjectOptions{})
			if err != nil || o == nil {
				t.Errorf("service FindObject in probe = %+v, %v", o, err)
			}
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	err = e.caller(t, user2, func(ctx context.Context, tx core.Tx) error {
		return tx.Probe(ctx, func(ctx context.Context, caller, _ core.Tx) error {
			_, err := caller.InsertObject(ctx, write("b", "x", "u1"))
			return err
		})
	})
	wantCode(t, err, core.CodeAccessDenied)

	// A versioned delete by the caller only touches the rows it may
	// delete.
	if err := e.caller(t, user2, func(ctx context.Context, tx core.Tx) error {
		deleted, err := tx.DeleteCurrent(ctx, "b", []string{"mine"}, core.DeleteOptions{Status: core.VersioningEnabled, OwnerID: "u2"})
		if err != nil {
			return err
		}
		if len(deleted) != 0 {
			t.Errorf("DeleteCurrent of another's object = %+v, want none", deleted)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		objs, err := tx.FindCurrent(ctx, "b", []string{"mine", "probe"}, core.LockNone)
		if err != nil || len(objs) != 1 || objs[0].Name != "mine" || objs[0].IsDeleteMarker {
			t.Errorf("current rows = %+v, %v, want only mine", objs, err)
		}
		return nil
	})
}

func TestMultipart(t *testing.T) {
	e := newEnv(t)
	e.bucket(t, "b", core.VersioningDisabled)
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		_, err := tx.CreateMultipartUpload(ctx, core.MultipartUpload{ID: "u-none", BucketID: "none", Key: "k", Version: "v"})
		wantCode(t, err, core.CodeNoSuchBucket)
		for _, id := range []string{"u2", "u1"} {
			if _, err := tx.CreateMultipartUpload(ctx, core.MultipartUpload{ID: id, BucketID: "b", Key: "k", Version: "v-" + id, OwnerID: "u1"}); err != nil {
				return err
			}
		}
		if _, err := tx.CreateMultipartUpload(ctx, core.MultipartUpload{ID: "u3", BucketID: "b", Key: "other/k", Version: "v"}); err != nil {
			return err
		}
		n, err := tx.AddMultipartProgress(ctx, "u1", 5)
		if err != nil || n != 5 {
			t.Errorf("AddMultipartProgress = %d, %v, want = 5", n, err)
		}
		_, err = tx.AddMultipartProgress(ctx, "none", 5)
		wantCode(t, err, core.CodeNoSuchUpload)

		for _, n := range []int{3, 1, 2, 1} {
			if _, err := tx.PutPart(ctx, core.Part{UploadID: "u1", BucketID: "b", Key: "k", Version: "v-u1", PartNumber: n, Size: int64(n), ETag: "e"}); err != nil {
				return err
			}
		}
		_, err = tx.PutPart(ctx, core.Part{UploadID: "none", BucketID: "b", Key: "k", PartNumber: 1})
		wantCode(t, err, core.CodeNoSuchUpload)
		parts, err := tx.ListParts(ctx, "u1", 1, 10)
		if err != nil || len(parts) != 2 || parts[0].PartNumber != 2 || parts[1].PartNumber != 3 {
			t.Errorf("ListParts = %+v, %v, want parts 2 and 3", parts, err)
		}

		ups, err := tx.ListMultipartUploads(ctx, "b", core.MultipartListOptions{Prefix: "k", Limit: 1})
		if err != nil || len(ups) != 2 || ups[0].ID != "u1" || ups[1].ID != "u2" {
			t.Errorf("ListMultipartUploads = %+v, %v, want u1 then u2", ups, err)
		}
		ups, err = tx.ListMultipartUploads(ctx, "b", core.MultipartListOptions{KeyMarker: "k", UploadIDMarker: "u1"})
		if err != nil || len(ups) != 2 || ups[0].ID != "u2" || ups[1].ID != "u3" {
			t.Errorf("ListMultipartUploads after u1 = %+v, %v, want u2 then u3", ups, err)
		}

		u, err := tx.FindMultipartUpload(ctx, "b", "k", "u1", core.LockUpdate)
		if err != nil || u.InProgressSize != 5 || u.OwnerID != "u1" {
			t.Errorf("FindMultipartUpload = %+v, %v", u, err)
		}
		if err := tx.DeleteMultipartUpload(ctx, "u1"); err != nil {
			return err
		}
		_, err = tx.FindMultipartUpload(ctx, "b", "k", "u1", core.LockNone)
		wantCode(t, err, core.CodeNoSuchUpload)
		parts, err = tx.ListParts(ctx, "u1", 0, 10)
		if err != nil || len(parts) != 0 {
			t.Errorf("parts after delete = %+v, %v, want none", parts, err)
		}
		return nil
	})
	// Callers cannot write uploads.
	err := e.caller(t, user1, func(ctx context.Context, tx core.Tx) error {
		_, err := tx.AddMultipartProgress(ctx, "u2", 1)
		return err
	})
	wantCode(t, err, core.CodeAccessDenied)
}
