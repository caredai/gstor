package backend_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/caredai/gstor/libs/backend"
	"github.com/caredai/gstor/libs/backend/s3test"
	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/delivery"
	"github.com/caredai/gstor/libs/naming"
)

var srv *s3test.Server

func TestMain(m *testing.M) {
	os.Exit(s3test.Main(m, func(s *s3test.Server) { srv = s }))
}

// backends returns each backend under test.
func backends(t *testing.T) map[string]core.Backend {
	t.Helper()
	f, err := backend.NewFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	out := map[string]core.Backend{"file": f}
	if srv != nil {
		cfg := srv.Bucket(t)
		cfg.PartSize = backend.MinPartSize
		cfg.Concurrency = 2
		s, err := backend.NewS3(cfg)
		if err != nil {
			t.Fatal(err)
		}
		out["s3"] = s
	}
	return out
}

func each(t *testing.T, fn func(t *testing.T, b core.Backend)) {
	for name, b := range backends(t) {
		t.Run(name, func(t *testing.T) { fn(t, b) })
	}
}

func loc(key, version string) naming.Location {
	return naming.Location{Tenant: "t", Bucket: "b", Key: key, Version: version}
}

func put(t *testing.T, b core.Backend, l naming.Location, data string) core.ObjectMetadata {
	t.Helper()
	md, err := b.Put(t.Context(), l, strings.NewReader(data), core.PutOptions{
		ContentType: "text/plain", CacheControl: "max-age=60", Size: int64(len(data)),
	})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	return md
}

func read(t *testing.T, r *core.ObjectReader) string {
	t.Helper()
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestPutGetHead(t *testing.T) {
	each(t, func(t *testing.T, b core.Backend) {
		ctx := t.Context()
		l := loc("dir/hello world.txt", "v1")
		md := put(t, b, l, "hello, world")
		if md.ETag != `"e4d7f1b4ed2e42d15898f4b27b019da4"` || md.Size != 12 {
			t.Errorf("Put = %+v", md)
		}
		head, err := b.Head(ctx, l)
		if err != nil {
			t.Fatal(err)
		}
		if head.ETag != md.ETag || head.Size != 12 || head.Mimetype != "text/plain" || head.CacheControl != "max-age=60" || head.LastModified == nil {
			t.Errorf("Head = %+v", head)
		}

		r, err := b.Get(ctx, l, core.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := read(t, r); got != "hello, world" || r.Status != http.StatusOK {
			t.Errorf("Get = %q, %d", got, r.Status)
		}

		r, err = b.Get(ctx, l, core.GetOptions{Range: &delivery.ByteRange{Start: 7, End: 11}})
		if err != nil {
			t.Fatal(err)
		}
		if got := read(t, r); got != "world" || r.Status != http.StatusPartialContent || r.ContentRange != "bytes 7-11/12" || r.Metadata.Size != 12 {
			t.Errorf("ranged Get = %q, %d, %q, size %d", got, r.Status, r.ContentRange, r.Metadata.Size)
		}

		etag := md.ETag
		r, err = b.Get(ctx, l, core.GetOptions{Preconditions: delivery.Preconditions{IfNoneMatch: &etag}})
		if err != nil {
			t.Fatal(err)
		}
		if r.Status != http.StatusNotModified || r.Body != nil {
			t.Errorf("If-None-Match Get status = %d", r.Status)
		}
		other := `"other"`
		_, err = b.Get(ctx, l, core.GetOptions{Preconditions: delivery.Preconditions{IfMatch: &other}})
		if !core.HasCode(err, core.CodePreconditionFailed) {
			t.Errorf("If-Match Get error = %v, want PreconditionFailed", err)
		}

		_, err = b.Head(ctx, loc("missing", "v"))
		if !core.HasCode(err, core.CodeNoSuchKey) {
			t.Errorf("Head missing error = %v, want NoSuchKey", err)
		}
		_, err = b.Get(ctx, loc("missing", "v"), core.GetOptions{})
		if !core.HasCode(err, core.CodeNoSuchKey) {
			t.Errorf("Get missing error = %v, want NoSuchKey", err)
		}
	})
}

func TestStreamedPut(t *testing.T) {
	// An unknown size goes through a multipart upload in the S3 backend.
	data := make([]byte, 2*backend.MinPartSize+123)
	_, _ = rand.Read(data)
	each(t, func(t *testing.T, b core.Backend) {
		l := loc("big", "v")
		md, err := b.Put(t.Context(), l, io.NopCloser(bytes.NewReader(data)), core.PutOptions{ContentType: "application/x-big", Size: -1})
		if err != nil {
			t.Fatal(err)
		}
		if md.Size != int64(len(data)) || md.Mimetype != "application/x-big" {
			t.Errorf("Put = %+v", md)
		}
		r, err := b.Get(t.Context(), l, core.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := read(t, r); got != string(data) {
			t.Errorf("Get returned %d bytes, want %d equal bytes", len(got), len(data))
		}
		empty, err := b.Put(t.Context(), loc("empty", "v"), strings.NewReader(""), core.PutOptions{Size: -1})
		if err != nil || empty.Size != 0 {
			t.Errorf("empty streamed Put = %+v, %v", empty, err)
		}
	})
}

func TestPutBodyError(t *testing.T) {
	// A body that fails fails the write with its own error, whatever the
	// backend's client does on a failed send.
	cause := errors.New("bad body")
	body := func() io.Reader { return io.MultiReader(strings.NewReader("abc"), iotest.ErrReader(cause)) }
	each(t, func(t *testing.T, b core.Backend) {
		l := loc("failed", "v")
		if _, err := b.Put(t.Context(), l, body(), core.PutOptions{Size: 6}); !errors.Is(err, cause) {
			t.Errorf("Put: got = %v, want = %v", err, cause)
		}
		if _, err := b.Head(t.Context(), l); !core.HasCode(err, core.CodeNoSuchKey) {
			t.Errorf("Head: got = %v, want = not found", err)
		}
		id, err := b.CreateMultipart(t.Context(), loc("failed-mpu", "v"), core.PutOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.UploadPart(t.Context(), loc("failed-mpu", "v"), id, 1, body(), 6); !errors.Is(err, cause) {
			t.Errorf("UploadPart: got = %v, want = %v", err, cause)
		}
	})
}

func TestCopy(t *testing.T) {
	each(t, func(t *testing.T, b core.Backend) {
		ctx := t.Context()
		src := put(t, b, loc("src", "v"), "data")
		md, err := b.Copy(ctx, loc("src", "v"), loc("dst", "v"), core.CopyOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if md.ETag != src.ETag || md.Mimetype != "text/plain" || md.CacheControl != "max-age=60" {
			t.Errorf("Copy = %+v", md)
		}
		md, err = b.Copy(ctx, loc("src", "v"), loc("dst2", "v"), core.CopyOptions{Metadata: &core.PutOptions{ContentType: "image/png"}})
		if err != nil {
			t.Fatal(err)
		}
		if md.Mimetype != "image/png" || md.CacheControl != "" {
			t.Errorf("Copy with metadata = %+v", md)
		}
		other := `"other"`
		_, err = b.Copy(ctx, loc("src", "v"), loc("dst3", "v"), core.CopyOptions{Conditions: delivery.Preconditions{IfMatch: &other}})
		if !core.HasCode(err, core.CodePreconditionFailed) {
			t.Errorf("conditional Copy error = %v, want PreconditionFailed", err)
		}
		_, err = b.Copy(ctx, loc("missing", "v"), loc("dst4", "v"), core.CopyOptions{})
		if !core.HasCode(err, core.CodeNoSuchKey) {
			t.Errorf("Copy of missing error = %v, want NoSuchKey", err)
		}
	})
}

func TestDelete(t *testing.T) {
	each(t, func(t *testing.T, b core.Backend) {
		ctx := t.Context()
		put(t, b, loc("a", "1"), "x")
		put(t, b, loc("a", "2"), "x")
		locs := []naming.Location{loc("a", "1"), loc("missing", "1")}
		if _, ok := b.(*backend.File); ok {
			// RustFS refuses keys that XML listings cannot carry.
			put(t, b, loc("bad\x01key", "1"), "x")
			locs = append(locs, loc("bad\x01key", "1"))
		}
		res, err := b.Delete(ctx, locs...)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range res {
			if r.Err != nil {
				t.Errorf("Delete %s: %v", r.Location.BackendKey(), r.Err)
			}
		}
		if _, err := b.Head(ctx, loc("a", "1")); !core.HasCode(err, core.CodeNoSuchKey) {
			t.Errorf("Head after delete error = %v, want NoSuchKey", err)
		}
		if _, err := b.Head(ctx, loc("a", "2")); err != nil {
			t.Errorf("Head of kept version: %v", err)
		}

		put(t, b, naming.Location{Tenant: "t", Bucket: "c", Key: "x/y", Version: "1"}, "x")
		put(t, b, naming.Location{Tenant: "t", Bucket: "cc", Key: "x", Version: "1"}, "x")
		if err := b.DeletePrefix(ctx, "t/c/"); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Head(ctx, naming.Location{Tenant: "t", Bucket: "c", Key: "x/y", Version: "1"}); !core.HasCode(err, core.CodeNoSuchKey) {
			t.Errorf("Head under deleted prefix error = %v, want NoSuchKey", err)
		}
		if _, err := b.Head(ctx, naming.Location{Tenant: "t", Bucket: "cc", Key: "x", Version: "1"}); err != nil {
			t.Errorf("Head beside deleted prefix: %v", err)
		}
	})
}

func TestMultipart(t *testing.T) {
	part1 := bytes.Repeat([]byte("a"), backend.MinPartSize)
	each(t, func(t *testing.T, b core.Backend) {
		ctx := t.Context()
		l := loc("mp", "v")
		put(t, b, loc("src", "v"), "0123456789")
		id, err := b.CreateMultipart(ctx, l, core.PutOptions{ContentType: "text/plain"})
		if err != nil {
			t.Fatal(err)
		}
		e1, err := b.UploadPart(ctx, l, id, 1, bytes.NewReader(part1), int64(len(part1)))
		if err != nil {
			t.Fatal(err)
		}
		e2, lm, err := b.UploadPartCopy(ctx, l, id, 2, loc("src", "v"), &delivery.ByteRange{Start: 2, End: 4})
		if err != nil {
			t.Fatal(err)
		}
		if lm.IsZero() {
			t.Error("UploadPartCopy returned no last-modified time")
		}
		md, err := b.CompleteMultipart(ctx, l, id, []core.CompletedPart{{PartNumber: 1, ETag: e1}, {PartNumber: 2, ETag: e2}})
		if err != nil {
			t.Fatal(err)
		}
		if md.Size != int64(len(part1))+3 || md.Mimetype != "text/plain" {
			t.Errorf("CompleteMultipart = %+v", md)
		}
		r, err := b.Get(ctx, l, core.GetOptions{Range: &delivery.ByteRange{Start: int64(len(part1)) - 1, End: int64(len(part1)) + 2}})
		if err != nil {
			t.Fatal(err)
		}
		if got := read(t, r); got != "a234" {
			t.Errorf("completed object tail = %q, want = a234", got)
		}

		id, err = b.CreateMultipart(ctx, l, core.PutOptions{})
		if err != nil {
			t.Fatal(err)
		}
		_, err = b.CompleteMultipart(ctx, l, id, []core.CompletedPart{{PartNumber: 1, ETag: `"00000000000000000000000000000000"`}})
		if !core.HasCode(err, core.CodeInvalidPart) {
			t.Errorf("Complete with a missing part error = %v, want InvalidPart", err)
		}
		if err := b.AbortMultipart(ctx, l, id); err != nil {
			t.Fatal(err)
		}
		_, err = b.UploadPart(ctx, l, id, 1, strings.NewReader("x"), 1)
		if !core.HasCode(err, core.CodeNoSuchUpload) {
			t.Errorf("UploadPart after abort error = %v, want NoSuchUpload", err)
		}
	})
}

func TestPresignGet(t *testing.T) {
	each(t, func(t *testing.T, b core.Backend) {
		put(t, b, loc("p q", "v"), "presigned")
		u, err := b.PresignGet(t.Context(), loc("p q", "v"), time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(u, "http") {
			if u != "local:///t/b/p%20q/v" {
				t.Errorf("PresignGet = %q", u)
			}
			return
		}
		resp, err := http.Get(u) //nolint:noctx // test request
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK || string(body) != "presigned" {
			t.Errorf("presigned GET = %d %q", resp.StatusCode, body)
		}
	})
}

// source: src/test/tus.test.ts:1638
func TestFileKeys(t *testing.T) {
	f, err := backend.NewFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, key := range []string{"../x", "a/../../x", "a//b", "/abs"} {
		_, err := f.Put(context.Background(), naming.Location{Tenant: "t", Bucket: "b", Key: key, Version: "v"}, strings.NewReader("x"), core.PutOptions{Size: 1})
		if !core.HasCode(err, core.CodeInvalidKey) {
			t.Errorf("Put of key %q error = %v, want = %s", key, err, core.CodeInvalidKey)
		}
	}
}

// TestFilePut checks that Put describes the object as Head does, that a
// failed Put leaves nothing behind, and that files without headers are
// served.
func TestFilePut(t *testing.T) {
	dir := t.TempDir()
	f, err := backend.NewFile(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ctx := t.Context()
	l := loc("a/b.txt", "v1")
	md := put(t, f, l, "hello")
	head, err := f.Head(ctx, l)
	if err != nil {
		t.Fatal(err)
	}
	if head.ETag != md.ETag || head.Mimetype != md.Mimetype || !head.LastModified.Equal(*md.LastModified) {
		t.Errorf("Put = %+v, Head = %+v", md, head)
	}

	failed := loc("c/d.txt", "v1")
	body := io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(errors.New("client went away")))
	if _, err := f.Put(ctx, failed, body, core.PutOptions{Size: -1}); err == nil {
		t.Fatal("Put with a failing body: got = nil, want an error")
	}
	if _, err := f.Head(ctx, failed); !core.HasCode(err, core.CodeNoSuchKey) {
		t.Errorf("Head after failed Put: got = %v, want = NoSuchKey", err)
	}
	var files []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, _ error) error {
		if !d.IsDir() {
			files = append(files, p)
		}
		return nil
	})
	if len(files) != 1 {
		t.Errorf("files after failed Put: got = %q, want = the first object only", files)
	}

	// A file placed without headers gets defaults and a weak ETag.
	plain := loc("plain.bin", "v1")
	name := filepath.Join(dir, "data", filepath.FromSlash(plain.BackendKey()))
	if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte("raw"), 0o640); err != nil {
		t.Fatal(err)
	}
	head, err = f.Head(ctx, plain)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(head.ETag, `W/"`) || head.Mimetype != "application/octet-stream" || head.Size != 3 {
		t.Errorf("Head of a plain file: got = %+v, want = a weak ETag and the default type", head)
	}
}

func TestList(t *testing.T) {
	each(t, func(t *testing.T, b core.Backend) {
		ctx := t.Context()
		// "a!b/1" sorts before "a/1" in byte order, though the directory
		// a sorts before a!b.
		for _, l := range []naming.Location{loc("a", "1"), loc("a!b", "1"), loc("a/c", "2"), loc("z", "1")} {
			put(t, b, l, "xy")
		}
		put(t, b, naming.Location{Tenant: "t", Bucket: "bb", Key: "a", Version: "1"}, "x")
		if _, err := b.CreateMultipart(ctx, loc("m", "1"), core.PutOptions{}); err != nil {
			t.Fatal(err)
		}
		var got []string
		for o, err := range b.List(ctx, "t/b/") {
			if err != nil {
				t.Fatal(err)
			}
			if o.Size != 2 || o.LastModified.IsZero() {
				t.Errorf("List %s = %+v", o.Key, o)
			}
			got = append(got, o.Key)
		}
		want := []string{"t/b/a!b/1", "t/b/a/1", "t/b/a/c/2", "t/b/z/1"}
		if !slices.Equal(got, want) {
			t.Errorf("List = %v, want = %v", got, want)
		}
		for range b.List(ctx, "t/b/") {
			break // stopping early is allowed
		}
		for o, err := range b.List(ctx, "t/none/") {
			t.Errorf("List of an empty prefix = %+v, %v", o, err)
		}
	})
}

// source: src/test/s3-backend-encoding.test.ts:50, :79
func TestContentEncoding(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte("encoded payload"))
	_ = zw.Close()
	data := gz.String()
	each(t, func(t *testing.T, b core.Backend) {
		ctx := t.Context()
		for _, size := range []int64{int64(len(data)), -1} {
			l := loc(fmt.Sprintf("gzip-%d", size), "v")
			md, err := b.Put(ctx, l, strings.NewReader(data), core.PutOptions{
				ContentType: "application/octet-stream", CacheControl: "no-transform", ContentEncoding: "gzip", Size: size,
			})
			if err != nil {
				t.Fatal(err)
			}
			head, err := b.Head(ctx, l)
			if err != nil {
				t.Fatal(err)
			}
			if md.ContentEncoding != "gzip" || head.ContentEncoding != "gzip" || head.CacheControl != "no-transform" || head.Size != int64(len(data)) {
				t.Errorf("size %d: Put = %+v, Head = %+v", size, md, head)
			}
			r, err := b.Get(ctx, l, core.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if got := read(t, r); got != data {
				t.Errorf("size %d: bytes changed", size)
			}
		}
		// A copy with new metadata replaces the encoding, also with none.
		for _, enc := range []string{"br", ""} {
			dst := loc("copy-"+enc, "v")
			md, err := b.Copy(ctx, loc(fmt.Sprintf("gzip-%d", len(data)), "v"), dst, core.CopyOptions{Metadata: &core.PutOptions{
				ContentType: "application/octet-stream", CacheControl: "no-transform", ContentEncoding: enc,
			}})
			if err != nil {
				t.Fatal(err)
			}
			head, err := b.Head(ctx, dst)
			if err != nil {
				t.Fatal(err)
			}
			if md.ContentEncoding != enc || head.ContentEncoding != enc || head.CacheControl != "no-transform" {
				t.Errorf("copy with encoding %q = %+v, Head = %+v", enc, md, head)
			}
			r, err := b.Get(ctx, dst, core.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if got := read(t, r); got != data {
				t.Errorf("copy with encoding %q changed the bytes", enc)
			}
		}
	})
}
