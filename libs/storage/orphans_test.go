package storage_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/naming"
	"github.com/caredai/gstor/libs/storage"
)

func TestOrphans(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, nil)
	e.bucket(t, "b", "")
	e.bucket(t, "bb", "")
	var c core.Object
	for _, n := range []string{"a", "a!b", "c"} {
		c = e.upload(t, "b", n, "x", false)
	}
	e.upload(t, "bb", "other", "x", false)
	// c loses its bytes; x/v999 has no row; a resumable upload in flight
	// is not an orphan.
	if _, err := e.backend.Delete(ctx, naming.Location{Tenant: tenant, Bucket: "b", Key: "c", Version: c.Version}); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"v999", "v998.info", "v998.part"} {
		if _, err := e.backend.Put(ctx, naming.Location{Tenant: tenant, Bucket: "b", Key: "x", Version: v}, strings.NewReader("yy"), core.PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	render := func(batch []storage.Orphan) []string {
		var out []string
		for _, o := range batch {
			out = append(out, fmt.Sprintf("%s %s/%s %d", o.Kind, o.Name, o.Version, o.Size))
		}
		return out
	}
	later := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)

	// source: src/storage/scanner/scanner.ts:28
	var got []string
	err := e.svc.ScanOrphans(ctx, "b", later, func(batch []storage.Orphan) error {
		got = append(got, render(batch)...)
		return nil
	})
	want := []string{"row c/" + c.Version + " 1", "bytes x/v999 2"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("ScanOrphans = %v, %v, want = %v", got, err, want)
	}
	// Nothing older than the writes.
	err = e.svc.ScanOrphans(ctx, "b", time.Time{}, func(batch []storage.Orphan) error {
		t.Errorf("ScanOrphans(zero time) = %v", render(batch))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	err = e.svc.ScanOrphans(ctx, "nope", later, func([]storage.Orphan) error { return nil })
	wantCode(t, err, core.CodeNoSuchBucket)
	err = e.svc.DeleteOrphans(ctx, "b", storage.DeleteOrphansRequest{Before: later}, nil)
	wantCode(t, err, core.CodeInvalidParameter)

	// source: src/storage/scanner/scanner.ts:80
	got = nil
	err = e.svc.DeleteOrphans(ctx, "b", storage.DeleteOrphansRequest{Before: later, Rows: true, Bytes: true}, func(batch []storage.Orphan) error {
		got = append(got, render(batch)...)
		return nil
	})
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("DeleteOrphans = %v, %v, want = %v", got, err, want)
	}
	if _, err := e.svc.FindObject(ctx, "b", "c", ""); !core.HasCode(err, core.CodeNoSuchKey) {
		t.Errorf("Info(c) after DeleteOrphans error = %v, want NoSuchKey", err)
	}
	var backups []core.ObjectBackupJob
	for _, j := range e.store.Jobs() {
		if b, ok := j.(core.ObjectBackupJob); ok {
			backups = append(backups, b)
		}
	}
	wantJob := core.ObjectBackupJob{Tenant: tenant, BucketID: "b", Name: "x", Version: "v999", DeleteOriginal: true}
	if len(backups) != 1 || backups[0] != wantJob {
		t.Errorf("backup jobs = %+v, want = %+v", backups, wantJob)
	}
}
