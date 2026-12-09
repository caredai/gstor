package storage_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/storage"
)

// failingReader yields its data, then fails.
type failingReader struct{ r io.Reader }

func (f *failingReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if errors.Is(err, io.EOF) {
		return n, errors.New("connection reset")
	}
	return n, err
}

func TestResumable(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, nil)
	e.bucket(t, "b", "")
	const part = storage.MinResumablePartSize
	data := bytes.Repeat([]byte("0123456789"), (part+3)/10+1)[:part+3]

	u, err := e.svc.CreateResumable(ctx, storage.ResumableRequest{BucketID: "b", Name: "f.bin", Length: int64(len(data)), ContentType: "text/plain", Metadata: "x eQ=="})
	if err != nil {
		t.Fatalf("CreateResumable() error = %v", err)
	}
	write := func(offset int64, body io.Reader) (*storage.ResumableUpload, error) {
		return e.svc.WriteResumable(ctx, "b", "f.bin", u.Version, "u1", offset, body)
	}
	// An incomplete part waits as the tail.
	got, err := write(0, bytes.NewReader(data[:1<<20]))
	if err != nil || got.Offset != 1<<20 || got.Object != nil {
		t.Fatalf("WriteResumable(0) = %+v, %v", got, err)
	}
	if _, err := write(0, bytes.NewReader(data[:1])); !errors.Is(err, storage.ErrResumableOffset) {
		t.Fatalf("WriteResumable(stale offset) error = %v, want = %v", err, storage.ErrResumableOffset)
	}
	// A full part is uploaded; a byte waits.
	got, err = write(1<<20, bytes.NewReader(data[1<<20:part+1]))
	if err != nil || got.Offset != part+1 {
		t.Fatalf("WriteResumable(1 MiB) = %+v, %v", got, err)
	}
	// A body that fails keeps what arrived.
	got, err = write(part+1, &failingReader{r: bytes.NewReader(data[part+1 : part+2])})
	if err == nil || got.Offset != part+2 {
		t.Fatalf("WriteResumable(failing) = %+v, %v", got, err)
	}
	head, err := e.svc.GetResumable(ctx, "b", "f.bin", u.Version, "u1")
	if err != nil || head.Offset != part+2 || head.Metadata != "x eQ==" || head.Length != int64(len(data)) {
		t.Fatalf("GetResumable() = %+v, %v", head, err)
	}
	// The last byte completes the object; extra bytes are ignored.
	got, err = write(part+2, strings.NewReader(string(data[part+2:])+"extra"))
	if err != nil || got.Object == nil || !got.Done() {
		t.Fatalf("WriteResumable(last) = %+v, %v", got, err)
	}
	stored, _ := e.backend.Bytes(e.loc("b", "f.bin", u.Version))
	if !bytes.Equal(stored, data) || got.Object.Metadata.Mimetype != "text/plain" {
		t.Fatalf("stored %d bytes, mimetype %q, want = %d bytes", len(stored), got.Object.Metadata.Mimetype, len(data))
	}
	for _, k := range e.backend.Keys() {
		if strings.HasSuffix(k, ".info") || strings.HasSuffix(k, ".part") {
			t.Errorf("leftover upload state %s", k)
		}
	}
	_, err = e.svc.GetResumable(ctx, "b", "f.bin", u.Version, "u1")
	wantCode(t, err, core.CodeNoSuchUpload)
	if got, want := e.jobs(), "ObjectCreated:Post(f.bin@v001 +5242883/+1)"; got != want {
		t.Errorf("jobs = %q, want = %q", got, want)
	}

	// A create-only upload over the live object is refused at creation.
	_, err = e.svc.CreateResumable(ctx, storage.ResumableRequest{BucketID: "b", Name: "f.bin", Length: 1})
	wantCode(t, err, core.CodeKeyAlreadyExists)

	// Termination drops the upload.
	u2, err := e.svc.CreateResumable(ctx, storage.ResumableRequest{BucketID: "b", Name: "g", Length: 10})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.WriteResumable(ctx, "b", "g", u2.Version, "u1", 0, strings.NewReader("abc")); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteResumable(ctx, "b", "g", u2.Version, "u1"); err != nil {
		t.Fatalf("DeleteResumable() error = %v", err)
	}
	_, err = e.svc.WriteResumable(ctx, "b", "g", u2.Version, "u1", 3, strings.NewReader("d"))
	wantCode(t, err, core.CodeNoSuchUpload)

	// An empty upload commits at creation.
	u3, err := e.svc.CreateResumable(ctx, storage.ResumableRequest{BucketID: "b", Name: "empty", Length: 0})
	if err != nil || u3.Object == nil || u3.Object.Metadata.Size != 0 {
		t.Fatalf("CreateResumable(empty) = %+v, %v", u3, err)
	}
}

func TestResumableLimits(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, nil)
	e.bucket(t, "b", "")
	_, err := e.svc.CreateResumable(ctx, storage.ResumableRequest{BucketID: "b", Name: "huge", Length: core.DefaultFileSizeLimit + 1})
	wantCode(t, err, core.CodeEntityTooLarge)
	_, err = e.svc.CreateResumable(ctx, storage.ResumableRequest{BucketID: "missing", Name: "x", Length: 1})
	wantCode(t, err, core.CodeNoSuchBucket)
}
