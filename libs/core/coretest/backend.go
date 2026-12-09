package coretest

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"iter"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/delivery"
	"github.com/caredai/gstor/libs/naming"
)

type blob struct {
	data []byte
	md   core.ObjectMetadata
}

type upload struct {
	loc   naming.Location
	opts  core.PutOptions
	parts map[int][]byte
}

// Backend is an in-memory core.Backend. It buffers objects, which only a
// test may do.
type Backend struct {
	mu      sync.Mutex
	blobs   map[string]blob
	uploads map[string]*upload
	now     time.Time
	ids     int
	// FailPut, when set, is returned by Put.
	FailPut error
}

// NewBackend returns an empty backend.
func NewBackend() *Backend {
	return &Backend{
		blobs:   map[string]blob{},
		uploads: map[string]*upload{},
		now:     time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
}

// Keys returns the stored backend keys in order.
func (b *Backend) Keys() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Sorted(maps.Keys(b.blobs))
}

// Bytes returns the bytes stored at loc.
func (b *Backend) Bytes(loc naming.Location) ([]byte, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	o, ok := b.blobs[loc.BackendKey()]
	return o.data, ok
}

func (b *Backend) store(loc naming.Location, data []byte, opts core.PutOptions) core.ObjectMetadata {
	b.now = b.now.Add(time.Second)
	sum := md5.Sum(data)
	lm := b.now
	md := core.ObjectMetadata{
		ETag:            `"` + hex.EncodeToString(sum[:]) + `"`,
		Size:            int64(len(data)),
		ContentLength:   int64(len(data)),
		Mimetype:        opts.ContentType,
		CacheControl:    opts.CacheControl,
		ContentEncoding: opts.ContentEncoding,
		LastModified:    &lm,
		HTTPStatusCode:  http.StatusOK,
	}
	b.blobs[loc.BackendKey()] = blob{data: data, md: md}
	return md
}

func missing(loc naming.Location) error { return core.NoSuchKey(loc.Key) }

// Get implements core.Backend.
func (b *Backend) Get(_ context.Context, loc naming.Location, opts core.GetOptions) (*core.ObjectReader, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	o, ok := b.blobs[loc.BackendKey()]
	if !ok {
		return nil, missing(loc)
	}
	switch opts.Preconditions.EvaluateRead(o.md.ETag, *o.md.LastModified) {
	case delivery.NotModified:
		return &core.ObjectReader{Metadata: o.md, Status: http.StatusNotModified}, nil
	case delivery.PreconditionFailed:
		return nil, core.PreconditionFailed()
	}
	r := &core.ObjectReader{Metadata: o.md, Status: http.StatusOK, Body: io.NopCloser(bytes.NewReader(o.data))}
	if opts.Range != nil {
		rg := *opts.Range
		r.Status = http.StatusPartialContent
		r.ContentRange = rg.ContentRange(o.md.Size)
		r.Body = io.NopCloser(bytes.NewReader(o.data[rg.Start : rg.End+1]))
		r.Metadata.ContentLength = rg.Length()
	}
	return r, nil
}

// Head implements core.Backend.
func (b *Backend) Head(_ context.Context, loc naming.Location) (core.ObjectMetadata, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	o, ok := b.blobs[loc.BackendKey()]
	if !ok {
		return core.ObjectMetadata{}, missing(loc)
	}
	return o.md, nil
}

// Put implements core.Backend.
func (b *Backend) Put(_ context.Context, loc naming.Location, body io.Reader, opts core.PutOptions) (core.ObjectMetadata, error) {
	if b.FailPut != nil {
		return core.ObjectMetadata{}, b.FailPut
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return core.ObjectMetadata{}, fmt.Errorf("read body: %w", err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.store(loc, data, opts), nil
}

// Copy implements core.Backend.
func (b *Backend) Copy(_ context.Context, src, dst naming.Location, opts core.CopyOptions) (core.ObjectMetadata, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	o, ok := b.blobs[src.BackendKey()]
	if !ok {
		return core.ObjectMetadata{}, missing(src)
	}
	if opts.Conditions.EvaluateCopySource(o.md.ETag, *o.md.LastModified) != delivery.Proceed {
		return core.ObjectMetadata{}, core.PreconditionFailed()
	}
	put := core.PutOptions{ContentType: o.md.Mimetype, CacheControl: o.md.CacheControl, ContentEncoding: o.md.ContentEncoding}
	if opts.Metadata != nil {
		put = *opts.Metadata
	}
	return b.store(dst, slices.Clone(o.data), put), nil
}

// Delete implements core.Backend.
func (b *Backend) Delete(_ context.Context, locs ...naming.Location) ([]core.DeleteResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]core.DeleteResult, 0, len(locs))
	for _, l := range locs {
		delete(b.blobs, l.BackendKey())
		out = append(out, core.DeleteResult{Location: l})
	}
	return out, nil
}

// DeletePrefix implements core.Backend.
func (b *Backend) DeletePrefix(_ context.Context, prefix string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for k := range b.blobs {
		if strings.HasPrefix(k, prefix) {
			delete(b.blobs, k)
		}
	}
	return nil
}

// List implements core.Backend.
func (b *Backend) List(_ context.Context, prefix string) iter.Seq2[core.BackendObject, error] {
	b.mu.Lock()
	var out []core.BackendObject
	for _, k := range slices.Sorted(maps.Keys(b.blobs)) {
		if strings.HasPrefix(k, prefix) {
			o := core.BackendObject{Key: k, Size: int64(len(b.blobs[k].data))}
			if lm := b.blobs[k].md.LastModified; lm != nil {
				o.LastModified = *lm
			}
			out = append(out, o)
		}
	}
	b.mu.Unlock()
	return func(yield func(core.BackendObject, error) bool) {
		for _, o := range out {
			if !yield(o, nil) {
				return
			}
		}
	}
}

// CreateMultipart implements core.Backend.
func (b *Backend) CreateMultipart(_ context.Context, loc naming.Location, opts core.PutOptions) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ids++
	id := fmt.Sprintf("upload-%d", b.ids)
	b.uploads[id] = &upload{loc: loc, opts: opts, parts: map[int][]byte{}}
	return id, nil
}

// UploadPart implements core.Backend.
func (b *Backend) UploadPart(_ context.Context, _ naming.Location, uploadID string, part int, body io.Reader, _ int64) (string, error) {
	data, err := io.ReadAll(body)
	if err != nil {
		return "", fmt.Errorf("read part: %w", err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	u, ok := b.uploads[uploadID]
	if !ok {
		return "", core.NoSuchUpload(uploadID)
	}
	u.parts[part] = data
	sum := md5.Sum(data)
	return `"` + hex.EncodeToString(sum[:]) + `"`, nil
}

// UploadPartCopy implements core.Backend.
func (b *Backend) UploadPartCopy(_ context.Context, _ naming.Location, uploadID string, part int, src naming.Location, r *delivery.ByteRange) (string, time.Time, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	u, ok := b.uploads[uploadID]
	if !ok {
		return "", time.Time{}, core.NoSuchUpload(uploadID)
	}
	o, ok := b.blobs[src.BackendKey()]
	if !ok {
		return "", time.Time{}, missing(src)
	}
	data := o.data
	if r != nil {
		data = data[r.Start : r.End+1]
	}
	u.parts[part] = slices.Clone(data)
	sum := md5.Sum(data)
	return `"` + hex.EncodeToString(sum[:]) + `"`, b.now, nil
}

// CompleteMultipart implements core.Backend.
func (b *Backend) CompleteMultipart(_ context.Context, loc naming.Location, uploadID string, parts []core.CompletedPart) (core.ObjectMetadata, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	u, ok := b.uploads[uploadID]
	if !ok {
		return core.ObjectMetadata{}, core.NoSuchUpload(uploadID)
	}
	var data []byte
	for _, p := range parts {
		d, ok := u.parts[p.PartNumber]
		if !ok {
			return core.ObjectMetadata{}, core.InvalidPart(p.PartNumber)
		}
		data = append(data, d...)
	}
	delete(b.uploads, uploadID)
	return b.store(loc, data, u.opts), nil
}

// AbortMultipart implements core.Backend.
func (b *Backend) AbortMultipart(_ context.Context, _ naming.Location, uploadID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.uploads, uploadID)
	return nil
}

// PresignGet implements core.Backend.
func (b *Backend) PresignGet(_ context.Context, loc naming.Location, ttl time.Duration) (string, error) {
	return fmt.Sprintf("mem://%s?ttl=%d", loc.BackendKey(), int(ttl.Seconds())), nil
}

var _ core.Backend = (*Backend)(nil)
