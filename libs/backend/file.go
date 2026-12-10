package backend

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/delivery"
	"github.com/caredai/gstor/libs/naming"
)

// The file backend's layout under its root.
const (
	dataDir      = "data"
	multipartDir = "multiparts"
	uploadFile   = "upload.json"
	// metaAttr is the extended attribute holding an object's headers.
	metaAttr = "user.gstor.meta"
)

// File is a core.Backend on a local directory. Object bytes live under
// data/<backend key> with their headers, as JSON, in the metaAttr
// extended attribute; multipart uploads live under multiparts/<id>. Every
// path is opened through an os.Root, so no key escapes the root.
type File struct {
	root *os.Root
	now  func() time.Time
}

var _ core.Backend = (*File)(nil)

// fileMeta is the headers of an object or an upload.
type fileMeta struct {
	ETag            string `json:"etag,omitempty"`
	ContentType     string `json:"content_type,omitempty"`
	CacheControl    string `json:"cache_control,omitempty"`
	ContentEncoding string `json:"content_encoding,omitempty"`
}

// NewFile returns the file backend rooted at dir, creating it if needed.
// The file system must support user extended attributes. now may be nil.
func NewFile(dir string, now func() time.Time) (*File, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("backend: create %s: %w", dir, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("backend: open %s: %w", dir, err)
	}
	if now == nil {
		now = time.Now
	}
	f := &File{root: root, now: now}
	if err := f.probe(); err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("backend: %s: %w", dir, err)
	}
	return f, nil
}

// probe checks that the root's file system keeps extended attributes.
func (f *File) probe() error {
	name := tempName("probe")
	file, err := f.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return fmt.Errorf("create %s: %w", name, err)
	}
	defer func() {
		_ = file.Close()
		_ = f.root.Remove(name)
	}()
	if err := setAttr(file, metaAttr, []byte("{}")); err != nil {
		return fmt.Errorf("the file system does not support extended attributes: %w", err)
	}
	return nil
}

// Close releases the root.
func (f *File) Close() error { return f.root.Close() }

// objectPath validates a backend key and returns its data path.
func objectPath(key string) (string, error) {
	if key == "" || strings.HasPrefix(key, "/") {
		return "", fmt.Errorf("backend: invalid key %q", key)
	}
	for seg := range strings.SplitSeq(key, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsRune(seg, 0) {
			return "", fmt.Errorf("backend: invalid key %q", key)
		}
	}
	return dataDir + "/" + key, nil
}

// path returns the data path of loc. A key the file system cannot hold,
// such as one with a ".." segment, is an invalid key.
func (f *File) path(loc naming.Location) (string, error) {
	p, err := objectPath(loc.BackendKey())
	if err != nil {
		return "", core.InvalidKey(loc.Key).Wrap(err)
	}
	return p, nil
}

func notExist(err error, loc naming.Location) error {
	if errors.Is(err, fs.ErrNotExist) {
		return core.NoSuchKey(loc.Key).Wrap(err)
	}
	return fmt.Errorf("backend: %s: %w", loc.BackendKey(), err)
}

func (m fileMeta) object(info fs.FileInfo) core.ObjectMetadata {
	lm := info.ModTime().UTC()
	md := core.ObjectMetadata{
		ETag: m.ETag, Mimetype: m.ContentType, CacheControl: m.CacheControl, ContentEncoding: m.ContentEncoding,
		Size: info.Size(), ContentLength: info.Size(), LastModified: &lm, HTTPStatusCode: http.StatusOK,
	}
	if md.Mimetype == "" {
		md.Mimetype = defaultMIME
	}
	if md.ETag == "" {
		// A file written without headers: a weak validator from its
		// modification time and size.
		md.ETag = fmt.Sprintf(`W/"%x-%x"`, info.ModTime().UnixNano(), info.Size())
	}
	return md
}

// describe returns the metadata of an open data file.
func describe(file *os.File, loc naming.Location) (core.ObjectMetadata, error) {
	info, err := file.Stat()
	if err != nil {
		return core.ObjectMetadata{}, fmt.Errorf("backend: stat %s: %w", loc.BackendKey(), err)
	}
	if info.IsDir() {
		return core.ObjectMetadata{}, core.NoSuchKey(loc.Key)
	}
	var m fileMeta
	b, err := getAttr(file, metaAttr)
	if err != nil {
		return core.ObjectMetadata{}, fmt.Errorf("backend: read headers of %s: %w", loc.BackendKey(), err)
	}
	if b != nil {
		if err := json.Unmarshal(b, &m); err != nil {
			return core.ObjectMetadata{}, fmt.Errorf("backend: decode headers of %s: %w", loc.BackendKey(), err)
		}
	}
	return m.object(info), nil
}

// open opens the data file of loc and describes it.
func (f *File) open(loc naming.Location) (*os.File, core.ObjectMetadata, error) {
	data, err := f.path(loc)
	if err != nil {
		return nil, core.ObjectMetadata{}, err
	}
	file, err := f.root.Open(data)
	if err != nil {
		return nil, core.ObjectMetadata{}, notExist(err, loc)
	}
	md, err := describe(file, loc)
	if err != nil {
		_ = file.Close()
		return nil, core.ObjectMetadata{}, err
	}
	return file, md, nil
}

// Head implements core.Backend.
func (f *File) Head(_ context.Context, loc naming.Location) (core.ObjectMetadata, error) {
	file, md, err := f.open(loc)
	if err != nil {
		return core.ObjectMetadata{}, err
	}
	_ = file.Close()
	return md, nil
}

// Get implements core.Backend. The open file is described, so the bytes
// read are the ones described.
func (f *File) Get(_ context.Context, loc naming.Location, opts core.GetOptions) (*core.ObjectReader, error) {
	file, md, err := f.open(loc)
	if err != nil {
		return nil, err
	}
	switch opts.Preconditions.EvaluateRead(md.ETag, *md.LastModified) {
	case delivery.NotModified:
		_ = file.Close()
		md.HTTPStatusCode = http.StatusNotModified
		return &core.ObjectReader{Metadata: md, Status: http.StatusNotModified}, nil
	case delivery.PreconditionFailed:
		_ = file.Close()
		return nil, core.PreconditionFailed()
	}
	r := &core.ObjectReader{Body: file, Metadata: md, Status: http.StatusOK}
	if rg := opts.Range; rg != nil {
		if rg.Start >= md.Size {
			_ = file.Close()
			return nil, core.InvalidRange()
		}
		end := min(rg.End, md.Size-1)
		if _, err := file.Seek(rg.Start, io.SeekStart); err != nil {
			_ = file.Close()
			return nil, fmt.Errorf("backend: seek %s: %w", loc.BackendKey(), err)
		}
		clamped := delivery.ByteRange{Start: rg.Start, End: end}
		r.Body = readCloser{io.LimitReader(file, clamped.Length()), file}
		r.Status = http.StatusPartialContent
		r.ContentRange = clamped.ContentRange(md.Size)
		r.Metadata.ContentLength = clamped.Length()
		r.Metadata.HTTPStatusCode = http.StatusPartialContent
	}
	return r, nil
}

type readCloser struct {
	io.Reader
	io.Closer
}

// tempName returns a fresh hidden name beside name.
func tempName(name string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return path.Join(path.Dir(name), "."+hex.EncodeToString(b[:])+".tmp")
}

// writeAtomic writes r to name through a temporary file, with one sync,
// and returns the MD5 of the bytes and the file's description. When meta
// is not nil it is stored, with the MD5 as its ETag, on the file before
// the sync, so the bytes and their headers become durable together.
func (f *File) writeAtomic(name string, r io.Reader, meta *fileMeta) (string, fs.FileInfo, error) {
	if err := f.root.MkdirAll(path.Dir(name), 0o750); err != nil {
		return "", nil, fmt.Errorf("backend: create directory of %s: %w", name, err)
	}
	tmp := tempName(name)
	file, err := f.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return "", nil, fmt.Errorf("backend: create %s: %w", tmp, err)
	}
	h := md5.New()
	_, err = io.Copy(io.MultiWriter(file, h), r)
	sum := hex.EncodeToString(h.Sum(nil))
	if err == nil && meta != nil {
		meta.ETag = `"` + sum + `"`
		var b []byte
		if b, err = json.Marshal(meta); err == nil {
			err = setAttr(file, metaAttr, b)
		}
	}
	var info fs.FileInfo
	if err == nil {
		err = file.Sync()
	}
	if err == nil {
		// The modification time survives the rename.
		info, err = file.Stat()
	}
	if cerr := file.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = f.root.Rename(tmp, name)
	}
	if err != nil {
		_ = f.root.Remove(tmp)
		return "", nil, fmt.Errorf("backend: write %s: %w", name, err)
	}
	return sum, info, nil
}

// Put implements core.Backend.
func (f *File) Put(ctx context.Context, loc naming.Location, body io.Reader, opts core.PutOptions) (core.ObjectMetadata, error) {
	data, err := f.path(loc)
	if err != nil {
		return core.ObjectMetadata{}, err
	}
	m := fileMeta{ContentType: opts.ContentType, CacheControl: opts.CacheControl, ContentEncoding: opts.ContentEncoding}
	_, info, err := f.writeAtomic(data, ctxReader{ctx, body}, &m)
	if err != nil {
		return core.ObjectMetadata{}, err
	}
	return m.object(info), nil
}

// ctxReader stops reading once its context is done.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// Copy implements core.Backend.
func (f *File) Copy(ctx context.Context, src, dst naming.Location, opts core.CopyOptions) (core.ObjectMetadata, error) {
	md, err := f.Head(ctx, src)
	if err != nil {
		return core.ObjectMetadata{}, err
	}
	if opts.Conditions.EvaluateCopySource(md.ETag, *md.LastModified) != delivery.Proceed {
		return core.ObjectMetadata{}, core.PreconditionFailed()
	}
	put := core.PutOptions{ContentType: md.Mimetype, CacheControl: md.CacheControl, ContentEncoding: md.ContentEncoding, Size: md.Size}
	if opts.Metadata != nil {
		put = *opts.Metadata
	}
	file, _, err := f.open(src)
	if err != nil {
		return core.ObjectMetadata{}, err
	}
	defer file.Close()
	return f.Put(ctx, dst, file, put)
}

// Delete implements core.Backend. A missing key counts as deleted.
func (f *File) Delete(ctx context.Context, locs ...naming.Location) ([]core.DeleteResult, error) {
	out := make([]core.DeleteResult, len(locs))
	for i, l := range locs {
		out[i] = core.DeleteResult{Location: l, Err: f.deleteKey(l.BackendKey())}
	}
	return out, ctx.Err()
}

func (f *File) deleteKey(key string) error {
	data, err := objectPath(key)
	if err != nil {
		return err
	}
	if err := f.root.Remove(data); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("backend: delete %s: %w", data, err)
	}
	f.pruneDirs(path.Dir(data))
	return nil
}

// pruneDirs removes empty directories from dir up to the layout's top
// directory; it stops at the first one that is not empty.
func (f *File) pruneDirs(dir string) {
	for strings.Contains(dir, "/") {
		if err := f.root.Remove(dir); err != nil {
			return
		}
		dir = path.Dir(dir)
	}
}

// DeletePrefix implements core.Backend.
func (f *File) DeletePrefix(_ context.Context, prefix string) error {
	if prefix == "" {
		return errors.New("backend: refusing to delete an empty prefix")
	}
	dir, rest := path.Split(dataDir + "/" + prefix)
	dir = strings.TrimSuffix(dir, "/")
	entries, err := fs.ReadDir(f.root.FS(), dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("backend: list %s: %w", dir, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), rest) {
			if err := f.root.RemoveAll(dir + "/" + e.Name()); err != nil {
				return fmt.Errorf("backend: delete %s/%s: %w", dir, e.Name(), err)
			}
		}
	}
	f.pruneDirs(dir)
	return nil
}

// uploadDir returns the directory of an upload, validating its ID.
func uploadDir(id string) (string, error) {
	if len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		return "", core.NoSuchUpload(id)
	}
	return multipartDir + "/" + id, nil
}

func partName(dir string, n int) string { return fmt.Sprintf("%s/part-%05d", dir, n) }

// tempFile matches the names tempName makes.
var tempFile = regexp.MustCompile(`^\.[0-9a-f]{16}\.tmp$`)

// List implements core.Backend. It reads the whole listing before yielding,
// since directory order is not key order.
func (f *File) List(_ context.Context, prefix string) iter.Seq2[core.BackendObject, error] {
	return func(yield func(core.BackendObject, error) bool) {
		dir, _ := path.Split(prefix)
		top := path.Clean(dataDir + "/" + dir)
		var out []core.BackendObject
		err := fs.WalkDir(f.root.FS(), top, func(name string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return fs.SkipAll
			}
			if err != nil {
				return err
			}
			if d.IsDir() || tempFile.MatchString(d.Name()) {
				return nil
			}
			key := strings.TrimPrefix(name, dataDir+"/")
			if !strings.HasPrefix(key, prefix) {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			out = append(out, core.BackendObject{Key: key, Size: info.Size(), LastModified: info.ModTime().UTC()})
			return nil
		})
		if err != nil {
			yield(core.BackendObject{}, fmt.Errorf("backend: list %s: %w", prefix, err))
			return
		}
		slices.SortFunc(out, func(a, b core.BackendObject) int { return strings.Compare(a.Key, b.Key) })
		for _, o := range out {
			if !yield(o, nil) {
				return
			}
		}
	}
}

// CreateMultipart implements core.Backend.
func (f *File) CreateMultipart(_ context.Context, _ naming.Location, opts core.PutOptions) (string, error) {
	var b [16]byte
	_, _ = rand.Read(b[:])
	id := hex.EncodeToString(b[:])
	dir, _ := uploadDir(id)
	enc, err := json.Marshal(fileMeta{
		ContentType: opts.ContentType, CacheControl: opts.CacheControl, ContentEncoding: opts.ContentEncoding,
	})
	if err != nil {
		return "", fmt.Errorf("backend: encode upload %s: %w", id, err)
	}
	if _, _, err := f.writeAtomic(dir+"/"+uploadFile, bytes.NewReader(enc), nil); err != nil {
		return "", err
	}
	return id, nil
}

func (f *File) upload(id string) (string, fileMeta, error) {
	dir, err := uploadDir(id)
	if err != nil {
		return "", fileMeta{}, err
	}
	b, err := f.root.ReadFile(dir + "/" + uploadFile)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fileMeta{}, core.NoSuchUpload(id)
	}
	if err != nil {
		return "", fileMeta{}, fmt.Errorf("backend: read upload %s: %w", id, err)
	}
	var m fileMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return "", fileMeta{}, fmt.Errorf("backend: decode upload %s: %w", id, err)
	}
	return dir, m, nil
}

// UploadPart implements core.Backend.
func (f *File) UploadPart(ctx context.Context, _ naming.Location, uploadID string, part int, body io.Reader, _ int64) (string, error) {
	dir, _, err := f.upload(uploadID)
	if err != nil {
		return "", err
	}
	sum, _, err := f.writeAtomic(partName(dir, part), ctxReader{ctx, body}, nil)
	if err != nil {
		return "", err
	}
	return `"` + sum + `"`, nil
}

// UploadPartCopy implements core.Backend.
func (f *File) UploadPartCopy(ctx context.Context, _ naming.Location, uploadID string, part int, src naming.Location, r *delivery.ByteRange) (string, time.Time, error) {
	dir, _, err := f.upload(uploadID)
	if err != nil {
		return "", time.Time{}, err
	}
	obj, err := f.Get(ctx, src, core.GetOptions{Range: r})
	if err != nil {
		return "", time.Time{}, err
	}
	defer obj.Body.Close()
	sum, _, err := f.writeAtomic(partName(dir, part), ctxReader{ctx, obj.Body}, nil)
	if err != nil {
		return "", time.Time{}, err
	}
	return `"` + sum + `"`, f.now().UTC(), nil
}

// CompleteMultipart implements core.Backend. The parts are checked against
// their ETags, then streamed into the object.
func (f *File) CompleteMultipart(ctx context.Context, loc naming.Location, uploadID string, parts []core.CompletedPart) (core.ObjectMetadata, error) {
	dir, m, err := f.upload(uploadID)
	if err != nil {
		return core.ObjectMetadata{}, err
	}
	if !slices.IsSortedFunc(parts, func(a, b core.CompletedPart) int { return a.PartNumber - b.PartNumber }) {
		return core.ObjectMetadata{}, core.InvalidPartOrder()
	}
	readers := make([]io.Reader, 0, len(parts))
	defer func() {
		for _, r := range readers {
			_ = r.(io.Closer).Close()
		}
	}()
	for _, p := range parts {
		file, err := f.root.Open(partName(dir, p.PartNumber))
		if err != nil {
			return core.ObjectMetadata{}, core.InvalidPart(p.PartNumber).Wrap(err)
		}
		readers = append(readers, file)
		h := md5.New()
		if _, err := io.Copy(h, file); err != nil {
			return core.ObjectMetadata{}, fmt.Errorf("backend: read part %d: %w", p.PartNumber, err)
		}
		if strings.Trim(p.ETag, `"`) != hex.EncodeToString(h.Sum(nil)) {
			return core.ObjectMetadata{}, core.InvalidPart(p.PartNumber)
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return core.ObjectMetadata{}, fmt.Errorf("backend: rewind part %d: %w", p.PartNumber, err)
		}
	}
	md, err := f.Put(ctx, loc, io.MultiReader(readers...), core.PutOptions{
		ContentType: m.ContentType, CacheControl: m.CacheControl, ContentEncoding: m.ContentEncoding, Size: -1,
	})
	if err != nil {
		return core.ObjectMetadata{}, err
	}
	if err := f.root.RemoveAll(dir); err != nil {
		return core.ObjectMetadata{}, fmt.Errorf("backend: remove upload %s: %w", uploadID, err)
	}
	return md, nil
}

// AbortMultipart implements core.Backend.
func (f *File) AbortMultipart(_ context.Context, _ naming.Location, uploadID string) error {
	dir, _, err := f.upload(uploadID)
	if err != nil {
		return err
	}
	if err := f.root.RemoveAll(dir); err != nil {
		return fmt.Errorf("backend: remove upload %s: %w", uploadID, err)
	}
	return nil
}

// PresignGet implements core.Backend: a local:/// URL relative to the data
// directory, which imgproxy reads with IMGPROXY_LOCAL_FILESYSTEM_ROOT set
// to it.
func (f *File) PresignGet(_ context.Context, loc naming.Location, _ time.Duration) (string, error) {
	if _, err := f.path(loc); err != nil {
		return "", err
	}
	return (&url.URL{Scheme: "local", Path: "/" + loc.BackendKey()}).String(), nil
}
