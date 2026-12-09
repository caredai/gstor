package storage_test

import (
	"context"
	"strings"
	"testing"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/storage"
)

func TestMultipart(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, nil)
	e.bucket(t, "b", "")
	u, err := e.svc.CreateMultipart(ctx, storage.CreateMultipartRequest{BucketID: "b", Key: "big", ContentType: "text/plain"})
	if err != nil {
		t.Fatalf("CreateMultipart() error = %v", err)
	}
	if _, err := e.svc.UploadPart(ctx, "b", "big", u.ID, "", 2, strings.NewReader("world"), 5); err != nil {
		t.Fatalf("UploadPart(2) error = %v", err)
	}
	if _, err := e.svc.UploadPart(ctx, "b", "big", u.ID, "", 1, strings.NewReader("hello "), 6); err != nil {
		t.Fatalf("UploadPart(1) error = %v", err)
	}
	_, err = e.svc.UploadPart(ctx, "b", "big", u.ID, "", 3, strings.NewReader("short"), 9)
	wantCode(t, err, core.CodeInvalidRequest)
	_, err = e.svc.UploadPart(ctx, "b", "big", u.ID, "", 0, strings.NewReader("x"), 1)
	wantCode(t, err, core.CodeInvalidArgument)
	_, err = e.svc.UploadPart(ctx, "b", "other", u.ID, "", 1, strings.NewReader("x"), 1)
	wantCode(t, err, core.CodeNoSuchUpload)

	parts, more, err := e.svc.ListParts(ctx, "b", "big", u.ID, 0, 1)
	if err != nil || len(parts) != 1 || parts[0].PartNumber != 1 || !more {
		t.Errorf("ListParts() = %+v, %v, %v", parts, more, err)
	}
	page, err := e.svc.ListMultipartUploads(ctx, "b", core.MultipartListOptions{})
	if err != nil || len(page.Uploads) != 1 || page.Truncated {
		t.Errorf("ListMultipartUploads() = %+v, %v", page, err)
	}

	_, err = e.svc.CompleteMultipart(ctx, storage.CompleteRequest{BucketID: "b", Key: "big", UploadID: u.ID, Parts: []core.CompletedPart{{PartNumber: 2}, {PartNumber: 1}}})
	wantCode(t, err, core.CodeInvalidPartOrder)
	o, err := e.svc.CompleteMultipart(ctx, storage.CompleteRequest{BucketID: "b", Key: "big", UploadID: u.ID})
	if err != nil {
		t.Fatalf("CompleteMultipart() error = %v", err)
	}
	data, _ := e.backend.Bytes(e.loc("b", "big", o.Version))
	if string(data) != "hello world" || o.Metadata.Mimetype != "text/plain" || o.Metadata.Size != 11 {
		t.Errorf("completed = %q, %+v", data, o.Metadata)
	}
	if got, want := e.jobs(), "ObjectCreated:Post(big@v001 +11/+1)"; got != want {
		t.Errorf("jobs = %q, want = %q", got, want)
	}
	_, _, err = e.svc.ListParts(ctx, "b", "big", u.ID, 0, 10)
	wantCode(t, err, core.CodeNoSuchUpload)

	// If-None-Match: * fails over an existing object.
	u2, err := e.svc.CreateMultipart(ctx, storage.CreateMultipartRequest{BucketID: "b", Key: "big"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.UploadPart(ctx, "b", "big", u2.ID, "", 1, strings.NewReader("x"), 1); err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.CompleteMultipart(ctx, storage.CompleteRequest{BucketID: "b", Key: "big", UploadID: u2.ID, CreateOnly: true})
	wantCode(t, err, core.CodePreconditionFailed)

	u3, err := e.svc.CreateMultipart(ctx, storage.CreateMultipartRequest{BucketID: "b", Key: "dir/x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.svc.UploadPartCopy(ctx, storage.CopyPartRequest{BucketID: "b", Key: "dir/x", UploadID: u3.ID, Part: 1, SourceBucketID: "b", SourceName: "big", Range: "bytes=0-4"}); err != nil {
		t.Fatalf("UploadPartCopy() error = %v", err)
	}
	page, err = e.svc.ListMultipartUploads(ctx, "b", core.MultipartListOptions{Delimiter: "/"})
	if err != nil || len(page.CommonPrefixes) != 1 || page.CommonPrefixes[0] != "dir/" {
		t.Errorf("ListMultipartUploads(delimiter) = %+v, %v", page, err)
	}
	if err := e.svc.AbortMultipart(ctx, "b", "dir/x", u3.ID, ""); err != nil {
		t.Errorf("AbortMultipart() error = %v", err)
	}
}

func TestMultipartSizeLimit(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, nil)
	size := int64(4)
	if _, err := e.svc.CreateBucket(ctx, storage.CreateBucketRequest{Name: "b", FileSizeLimit: storage.SizeLimit{Bytes: &size}}); err != nil {
		t.Fatal(err)
	}
	u, err := e.svc.CreateMultipart(ctx, storage.CreateMultipartRequest{BucketID: "b", Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.UploadPart(ctx, "b", "k", u.ID, "", 1, strings.NewReader("abc"), 3); err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.UploadPart(ctx, "b", "k", u.ID, "", 2, strings.NewReader("de"), 2)
	wantCode(t, err, core.CodeEntityTooLarge)
	if _, err := e.svc.UploadPart(ctx, "b", "k", u.ID, "", 2, strings.NewReader("d"), 1); err != nil {
		t.Errorf("UploadPart(within limit) error = %v", err)
	}
}
