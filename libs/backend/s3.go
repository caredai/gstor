package backend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/delivery"
	"github.com/caredai/gstor/libs/naming"
)

// S3 limits.
const (
	// MaxPutSize is the largest body a single PutObject takes.
	MaxPutSize = 5 << 30
	// MinPartSize is the smallest part S3 accepts, except the last.
	MinPartSize = 5 << 20
	// maxDeleteKeys is the most keys one DeleteObjects call takes.
	maxDeleteKeys = 1000
	defaultMIME   = "application/octet-stream"
)

// S3Config configures the S3 backend.
type S3Config struct {
	// Bucket is the S3 bucket that holds every tenant's objects.
	Bucket string
	// Region is the bucket's region; "us-east-1" when empty.
	Region string
	// Endpoint is the service URL, for S3-compatible stores; empty uses
	// AWS.
	Endpoint string
	// ForcePathStyle addresses the bucket in the path, not the host.
	ForcePathStyle bool
	// AccessKeyID and SecretAccessKey are static credentials; empty uses
	// anonymous access.
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	// PartSize is the part size of streamed uploads; zero means 16 MiB.
	PartSize int64
	// Concurrency is how many parts of one streamed upload are in flight;
	// zero means 4.
	Concurrency int
	// HTTPClient sends the requests; nil uses a default client.
	HTTPClient *http.Client
	// Now returns the current time; nil uses time.Now.
	Now func() time.Time
}

// S3 is a core.Backend on an S3 bucket.
type S3 struct {
	client  *s3.Client
	presign *s3.PresignClient
	cfg     S3Config
	parts   *sync.Pool
	// raw addresses objects by their bare keys.
	raw bool
}

var (
	_ core.Backend    = (*S3)(nil)
	_ core.PartLister = (*S3)(nil)
)

// NewS3 returns the backend of cfg.
func NewS3(cfg S3Config) (*S3, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("backend: S3 bucket is required")
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	if cfg.PartSize == 0 {
		cfg.PartSize = 16 << 20
	}
	if cfg.PartSize < MinPartSize {
		return nil, fmt.Errorf("backend: part size %d is below the S3 minimum %d", cfg.PartSize, MinPartSize)
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 4
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	opts := s3.Options{
		Region:       cfg.Region,
		UsePathStyle: cfg.ForcePathStyle,
		// S3-compatible stores do not all support the default checksums,
		// and streamed bodies cannot be hashed up front.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}
	if cfg.Endpoint != "" {
		opts.BaseEndpoint = aws.String(cfg.Endpoint)
	}
	if cfg.AccessKeyID != "" {
		opts.Credentials = credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, cfg.SessionToken)
	}
	if cfg.HTTPClient != nil {
		opts.HTTPClient = cfg.HTTPClient
	}
	client := s3.New(opts)
	b := &S3{client: client, presign: s3.NewPresignClient(client), cfg: cfg, parts: &sync.Pool{}}
	b.parts.New = func() any { buf := make([]byte, cfg.PartSize); return &buf }
	return b, nil
}

// Raw returns the backend of another bucket, with the same client, that
// addresses objects by Location.Key alone: the bucket of an Iceberg table
// warehouse, whose keys the catalog chooses.
func (b *S3) Raw(bucket string) *S3 {
	cp := &S3{client: b.client, presign: b.presign, cfg: b.cfg, parts: b.parts, raw: true}
	cp.cfg.Bucket = bucket
	return cp
}

// keyOf returns the object key of a location.
func (b *S3) keyOf(loc naming.Location) string {
	if b.raw {
		return loc.Key
	}
	return loc.BackendKey()
}

// unsignedPayload sends a streamed body without hashing it first.
func unsignedPayload(o *s3.Options) {
	o.APIOptions = append(o.APIOptions, v4.SwapComputePayloadSHA256ForUnsignedPayloadMiddleware)
}

func (b *S3) key(loc naming.Location) *string { return aws.String(b.keyOf(loc)) }

func headers(opts core.PutOptions) (contentType, cacheControl, contentEncoding *string) {
	ct := opts.ContentType
	if ct == "" {
		ct = defaultMIME
	}
	return aws.String(ct), optional(opts.CacheControl), optional(opts.ContentEncoding)
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// metadata builds the metadata of a response's headers.
func metadata(eTag, contentType, cacheControl, contentEncoding *string, lastModified *time.Time, length *int64, status int) core.ObjectMetadata {
	md := core.ObjectMetadata{
		ETag:            aws.ToString(eTag),
		Mimetype:        aws.ToString(contentType),
		CacheControl:    aws.ToString(cacheControl),
		ContentEncoding: aws.ToString(contentEncoding),
		ContentLength:   aws.ToInt64(length),
		Size:            aws.ToInt64(length),
		HTTPStatusCode:  status,
	}
	if md.Mimetype == "" {
		md.Mimetype = defaultMIME
	}
	if lastModified != nil {
		lm := lastModified.UTC()
		md.LastModified = &lm
	}
	return md
}

// Get implements core.Backend.
func (b *S3) Get(ctx context.Context, loc naming.Location, opts core.GetOptions) (*core.ObjectReader, error) {
	in := &s3.GetObjectInput{
		Bucket:            aws.String(b.cfg.Bucket),
		Key:               b.key(loc),
		IfMatch:           opts.Preconditions.IfMatch,
		IfNoneMatch:       opts.Preconditions.IfNoneMatch,
		IfModifiedSince:   opts.Preconditions.IfModifiedSince,
		IfUnmodifiedSince: opts.Preconditions.IfUnmodifiedSince,
	}
	if r := opts.Range; r != nil {
		in.Range = aws.String(fmt.Sprintf("bytes=%d-%d", r.Start, r.End))
	}
	out, err := b.client.GetObject(ctx, in)
	if err != nil {
		if status(err) == http.StatusNotModified {
			md, herr := b.Head(ctx, loc)
			if herr != nil {
				return nil, herr
			}
			md.HTTPStatusCode = http.StatusNotModified
			return &core.ObjectReader{Metadata: md, Status: http.StatusNotModified}, nil
		}
		return nil, mapError("get", err, loc, "")
	}
	st := http.StatusOK
	if opts.Range != nil && out.ContentRange != nil {
		st = http.StatusPartialContent
	}
	md := metadata(out.ETag, out.ContentType, out.CacheControl, out.ContentEncoding, out.LastModified, out.ContentLength, st)
	r := &core.ObjectReader{Body: out.Body, Metadata: md, Status: st}
	if st == http.StatusPartialContent {
		r.ContentRange = aws.ToString(out.ContentRange)
		if total, ok := rangeTotal(r.ContentRange); ok {
			r.Metadata.Size = total
		}
	}
	return r, nil
}

// rangeTotal reads the total of "bytes a-b/total".
func rangeTotal(cr string) (int64, bool) {
	_, total, ok := strings.Cut(cr, "/")
	if !ok || total == "*" {
		return 0, false
	}
	n, err := strconv.ParseInt(total, 10, 64)
	return n, err == nil
}

// Head implements core.Backend.
func (b *S3) Head(ctx context.Context, loc naming.Location) (core.ObjectMetadata, error) {
	out, err := b.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(b.cfg.Bucket), Key: b.key(loc)})
	if err != nil {
		return core.ObjectMetadata{}, mapError("head", err, loc, "")
	}
	return metadata(out.ETag, out.ContentType, out.CacheControl, out.ContentEncoding, out.LastModified, out.ContentLength, http.StatusOK), nil
}

// Put implements core.Backend.
func (b *S3) Put(ctx context.Context, loc naming.Location, body io.Reader, opts core.PutOptions) (core.ObjectMetadata, error) {
	if opts.Size < 0 || opts.Size > MaxPutSize {
		return b.putMultipart(ctx, loc, body, opts)
	}
	ct, cc, ce := headers(opts)
	br := &bodyReader{r: body}
	out, err := b.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(b.cfg.Bucket), Key: b.key(loc), Body: br, ContentLength: aws.Int64(opts.Size),
		ContentType: ct, CacheControl: cc, ContentEncoding: ce,
	}, unsignedPayload)
	if err != nil {
		return core.ObjectMetadata{}, br.cause(mapError("put", err, loc, ""))
	}
	now := b.cfg.Now()
	return metadata(out.ETag, ct, cc, ce, &now, aws.Int64(opts.Size), http.StatusOK), nil
}

// putMultipart streams body as a multipart upload, holding at most
// Concurrency+1 part buffers.
func (b *S3) putMultipart(ctx context.Context, loc naming.Location, body io.Reader, opts core.PutOptions) (core.ObjectMetadata, error) {
	id, err := b.CreateMultipart(ctx, loc, opts)
	if err != nil {
		return core.ObjectMetadata{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu     sync.Mutex
		parts  []core.CompletedPart
		first  error
		wg     sync.WaitGroup
		tokens = make(chan struct{}, b.cfg.Concurrency)
	)
	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if first == nil {
			first = err
			cancel()
		}
	}
	failed := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return first != nil
	}
	for n := 1; !failed(); n++ {
		if n > 10000 {
			fail(core.EntityTooLarge("object", "10000 parts"))
			break
		}
		buf := b.parts.Get().(*[]byte)
		size, rerr := io.ReadFull(body, *buf)
		if rerr != nil && !errors.Is(rerr, io.ErrUnexpectedEOF) && !errors.Is(rerr, io.EOF) {
			b.parts.Put(buf)
			fail(fmt.Errorf("read body: %w", rerr))
			break
		}
		if size == 0 && n > 1 {
			b.parts.Put(buf)
			break
		}
		tokens <- struct{}{}
		wg.Add(1)
		go func(n int, buf *[]byte, size int) {
			defer func() {
				b.parts.Put(buf)
				<-tokens
				wg.Done()
			}()
			eTag, err := b.UploadPart(ctx, loc, id, n, bytes.NewReader((*buf)[:size]), int64(size))
			if err != nil {
				fail(err)
				return
			}
			mu.Lock()
			parts = append(parts, core.CompletedPart{PartNumber: n, ETag: eTag})
			mu.Unlock()
		}(n, buf, size)
		if rerr != nil {
			break
		}
	}
	wg.Wait()
	if first != nil {
		if err := b.AbortMultipart(context.WithoutCancel(ctx), loc, id); err != nil && !core.HasCode(err, core.CodeNoSuchUpload) {
			return core.ObjectMetadata{}, errors.Join(first, err)
		}
		return core.ObjectMetadata{}, first
	}
	slices.SortFunc(parts, func(a, b core.CompletedPart) int { return a.PartNumber - b.PartNumber })
	return b.CompleteMultipart(ctx, loc, id, parts)
}

// copySource renders the CopySource of a location.
func (b *S3) copySource(loc naming.Location) *string {
	return aws.String(b.cfg.Bucket + "/" + url.PathEscape(b.keyOf(loc)))
}

// Copy implements core.Backend.
func (b *S3) Copy(ctx context.Context, src, dst naming.Location, opts core.CopyOptions) (core.ObjectMetadata, error) {
	in := &s3.CopyObjectInput{
		Bucket:                      aws.String(b.cfg.Bucket),
		Key:                         b.key(dst),
		CopySource:                  b.copySource(src),
		CopySourceIfMatch:           opts.Conditions.IfMatch,
		CopySourceIfNoneMatch:       opts.Conditions.IfNoneMatch,
		CopySourceIfModifiedSince:   opts.Conditions.IfModifiedSince,
		CopySourceIfUnmodifiedSince: opts.Conditions.IfUnmodifiedSince,
	}
	if opts.Metadata != nil {
		in.MetadataDirective = types.MetadataDirectiveReplace
		in.ContentType, in.CacheControl, in.ContentEncoding = headers(*opts.Metadata)
	}
	if _, err := b.client.CopyObject(ctx, in); err != nil {
		return core.ObjectMetadata{}, mapError("copy", err, src, "")
	}
	return b.Head(ctx, dst)
}

// Delete implements core.Backend. Keys go in batches of 1000, except keys
// with characters XML 1.0 cannot carry, which go one by one. A missing key
// counts as deleted.
func (b *S3) Delete(ctx context.Context, locs ...naming.Location) ([]core.DeleteResult, error) {
	keys := make([]string, len(locs))
	for i, l := range locs {
		keys[i] = b.keyOf(l)
	}
	errs := b.deleteKeys(ctx, keys)
	out := make([]core.DeleteResult, len(locs))
	for i, l := range locs {
		out[i] = core.DeleteResult{Location: l, Err: errs[i]}
	}
	return out, ctx.Err()
}

// deleteKeys deletes raw backend keys and returns each key's error.
func (b *S3) deleteKeys(ctx context.Context, keys []string) []error {
	errs := make([]error, len(keys))
	var batch []int
	flush := func() {
		if len(batch) > 0 {
			b.deleteBatch(ctx, keys, batch, errs)
			batch = batch[:0]
		}
	}
	for i, k := range keys {
		if !xmlSafe(k) {
			_, err := b.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(b.cfg.Bucket), Key: aws.String(k)})
			if err != nil && s3Code(err) != "NoSuchKey" {
				errs[i] = fmt.Errorf("backend: delete %s: %w", k, err)
			}
			continue
		}
		batch = append(batch, i)
		if len(batch) == maxDeleteKeys {
			flush()
		}
	}
	flush()
	return errs
}

func (b *S3) deleteBatch(ctx context.Context, keys []string, batch []int, errs []error) {
	objs := make([]types.ObjectIdentifier, len(batch))
	byKey := make(map[string]int, len(batch))
	for j, i := range batch {
		objs[j] = types.ObjectIdentifier{Key: aws.String(keys[i])}
		byKey[keys[i]] = i
	}
	res, err := b.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
		Bucket: aws.String(b.cfg.Bucket),
		Delete: &types.Delete{Objects: objs, Quiet: aws.Bool(false)},
	})
	if err != nil {
		for _, i := range batch {
			errs[i] = fmt.Errorf("backend: delete %s: %w", keys[i], err)
		}
		return
	}
	seen := make(map[int]bool, len(batch))
	for _, d := range res.Deleted {
		if i, ok := byKey[aws.ToString(d.Key)]; ok {
			seen[i] = true
		}
	}
	for _, e := range res.Errors {
		i, ok := byKey[aws.ToString(e.Key)]
		if !ok {
			continue
		}
		switch {
		case aws.ToString(e.Code) == "NoSuchKey":
			seen[i] = true
		case seen[i]:
			errs[i] = fmt.Errorf("backend: delete %s: conflicting results", keys[i])
		default:
			seen[i] = true
			errs[i] = fmt.Errorf("backend: delete %s: %s: %s", keys[i], aws.ToString(e.Code), aws.ToString(e.Message))
		}
	}
	for _, i := range batch {
		if !seen[i] {
			errs[i] = fmt.Errorf("backend: delete %s: no result for the key", keys[i])
		}
	}
}

// xmlSafe reports whether s holds only characters XML 1.0 allows.
func xmlSafe(s string) bool {
	for _, r := range s {
		ok := r == 0x9 || r == 0xA || r == 0xD ||
			r >= 0x20 && r <= 0xD7FF || r >= 0xE000 && r <= 0xFFFD || r >= 0x10000 && r <= 0x10FFFF
		if !ok {
			return false
		}
	}
	return true
}

// DeletePrefix implements core.Backend.
func (b *S3) DeletePrefix(ctx context.Context, prefix string) error {
	p := s3.NewListObjectsV2Paginator(b.client, &s3.ListObjectsV2Input{Bucket: aws.String(b.cfg.Bucket), Prefix: aws.String(prefix)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("backend: list %s: %w", prefix, err)
		}
		keys := make([]string, len(page.Contents))
		for i, o := range page.Contents {
			keys[i] = aws.ToString(o.Key)
		}
		if err := errors.Join(b.deleteKeys(ctx, keys)...); err != nil {
			return err
		}
	}
	return nil
}

// List implements core.Backend.
func (b *S3) List(ctx context.Context, prefix string) iter.Seq2[core.BackendObject, error] {
	return func(yield func(core.BackendObject, error) bool) {
		p := s3.NewListObjectsV2Paginator(b.client, &s3.ListObjectsV2Input{Bucket: aws.String(b.cfg.Bucket), Prefix: aws.String(prefix)})
		for p.HasMorePages() {
			page, err := p.NextPage(ctx)
			if err != nil {
				yield(core.BackendObject{}, fmt.Errorf("backend: list %s: %w", prefix, err))
				return
			}
			for _, o := range page.Contents {
				obj := core.BackendObject{Key: aws.ToString(o.Key), Size: aws.ToInt64(o.Size), LastModified: aws.ToTime(o.LastModified).UTC()}
				if !yield(obj, nil) {
					return
				}
			}
		}
	}
}

// CreateMultipart implements core.Backend.
func (b *S3) CreateMultipart(ctx context.Context, loc naming.Location, opts core.PutOptions) (string, error) {
	ct, cc, ce := headers(opts)
	out, err := b.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String(b.cfg.Bucket), Key: b.key(loc), ContentType: ct, CacheControl: cc, ContentEncoding: ce,
	})
	if err != nil {
		return "", mapError("create multipart upload", err, loc, "")
	}
	return aws.ToString(out.UploadId), nil
}

// UploadPart implements core.Backend.
func (b *S3) UploadPart(ctx context.Context, loc naming.Location, uploadID string, part int, body io.Reader, size int64) (string, error) {
	br := &bodyReader{r: body}
	out, err := b.client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket: aws.String(b.cfg.Bucket), Key: b.key(loc), UploadId: aws.String(uploadID),
		PartNumber: aws.Int32(int32(part)), Body: br, ContentLength: aws.Int64(size),
	}, unsignedPayload)
	if err != nil {
		return "", br.cause(mapError("upload part", err, loc, uploadID))
	}
	return aws.ToString(out.ETag), nil
}

// UploadPartCopy implements core.Backend.
func (b *S3) UploadPartCopy(ctx context.Context, dst naming.Location, uploadID string, part int, src naming.Location, r *delivery.ByteRange) (string, time.Time, error) {
	in := &s3.UploadPartCopyInput{
		Bucket: aws.String(b.cfg.Bucket), Key: b.key(dst), UploadId: aws.String(uploadID),
		PartNumber: aws.Int32(int32(part)), CopySource: b.copySource(src),
	}
	if r != nil {
		in.CopySourceRange = aws.String(fmt.Sprintf("bytes=%d-%d", r.Start, r.End))
	}
	out, err := b.client.UploadPartCopy(ctx, in)
	if err != nil {
		return "", time.Time{}, mapError("upload part copy", err, src, uploadID)
	}
	if out.CopyPartResult == nil {
		return "", time.Time{}, errors.New("backend: upload part copy returned no result")
	}
	return aws.ToString(out.CopyPartResult.ETag), aws.ToTime(out.CopyPartResult.LastModified).UTC(), nil
}

// CompleteMultipart implements core.Backend.
func (b *S3) CompleteMultipart(ctx context.Context, loc naming.Location, uploadID string, parts []core.CompletedPart) (core.ObjectMetadata, error) {
	done := make([]types.CompletedPart, len(parts))
	for i, p := range parts {
		done[i] = types.CompletedPart{PartNumber: aws.Int32(int32(p.PartNumber)), ETag: aws.String(p.ETag)}
	}
	_, err := b.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: aws.String(b.cfg.Bucket), Key: b.key(loc), UploadId: aws.String(uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: done},
	})
	if err != nil {
		return core.ObjectMetadata{}, mapError("complete multipart upload", err, loc, uploadID)
	}
	return b.Head(ctx, loc)
}

// AbortMultipart implements core.Backend.
func (b *S3) AbortMultipart(ctx context.Context, loc naming.Location, uploadID string) error {
	_, err := b.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket: aws.String(b.cfg.Bucket), Key: b.key(loc), UploadId: aws.String(uploadID),
	})
	return mapError("abort multipart upload", err, loc, uploadID)
}

// ListParts implements core.PartLister.
func (b *S3) ListParts(ctx context.Context, loc naming.Location, uploadID string, after, limit int) ([]core.Part, bool, error) {
	out, err := b.client.ListParts(ctx, &s3.ListPartsInput{
		Bucket: aws.String(b.cfg.Bucket), Key: b.key(loc), UploadId: aws.String(uploadID),
		PartNumberMarker: aws.String(strconv.Itoa(after)), MaxParts: aws.Int32(int32(min(limit, 1000))), //nolint:gosec // bounded above
	})
	if err != nil {
		return nil, false, mapError("list parts", err, loc, uploadID)
	}
	parts := make([]core.Part, 0, len(out.Parts))
	for _, p := range out.Parts {
		parts = append(parts, core.Part{
			PartNumber: int(aws.ToInt32(p.PartNumber)), Size: aws.ToInt64(p.Size),
			ETag: aws.ToString(p.ETag), CreatedAt: aws.ToTime(p.LastModified).UTC(),
		})
	}
	return parts, aws.ToBool(out.IsTruncated), nil
}

// PresignGet implements core.Backend.
func (b *S3) PresignGet(ctx context.Context, loc naming.Location, ttl time.Duration) (string, error) {
	req, err := b.presign.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(b.cfg.Bucket), Key: b.key(loc)},
		s3.WithPresignExpires(ttl))
	if err != nil {
		return "", fmt.Errorf("backend: presign %s: %w", loc.BackendKey(), err)
	}
	return req.URL, nil
}

// status returns the HTTP status of an S3 error, or 0.
func status(err error) int {
	if re, ok := errors.AsType[*awshttp.ResponseError](err); ok {
		return re.HTTPStatusCode()
	}
	return 0
}

// mapError translates S3 errors with a domain meaning.
func mapError(op string, err error, loc naming.Location, uploadID string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	code, msg := s3Code(err), ""
	if api, ok := errors.AsType[smithy.APIError](err); ok {
		msg = api.ErrorMessage()
	}
	var e *core.Error
	switch {
	case code == "NoSuchKey" || code == "NotFound" || code == "" && status(err) == http.StatusNotFound:
		e = core.NoSuchKey(loc.Key)
	case code == "NoSuchUpload":
		e = core.NoSuchUpload(uploadID)
	case code == "InvalidPart":
		e = core.InvalidPart(0)
		if msg != "" {
			e.Message = msg
		}
	case code == "InvalidPartOrder":
		e = core.InvalidPartOrder()
	case code == "EntityTooSmall":
		e = core.EntityTooSmall("part", "5MB")
	case code == "PreconditionFailed" || status(err) == http.StatusPreconditionFailed:
		e = core.PreconditionFailed()
	case code == "InvalidRange" || status(err) == http.StatusRequestedRangeNotSatisfiable:
		e = core.InvalidRange()
	case code == "SlowDown" || status(err) == http.StatusServiceUnavailable:
		e = core.SlowDown(msg)
	case status(err) != 0:
		// Any other answer of the backend keeps its status and code.
		e = core.BackendError(status(err), code)
	default:
		return fmt.Errorf("backend: %s %s: %w", op, loc.BackendKey(), err)
	}
	return e.Wrap(err)
}

// bodyReader remembers the first error, other than io.EOF, of a request
// body: the SDK retries a send whose body failed and, unable to rewind a
// stream, reports the failed rewind instead of the body's error.
type bodyReader struct {
	r   io.Reader
	err error
}

func (b *bodyReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && b.err == nil {
		b.err = err
	}
	return n, err //nolint:wrapcheck // io.Reader contract: io.EOF is returned as is.
}

// cause returns the body's error when it failed, else err.
func (b *bodyReader) cause(err error) error {
	if b.err != nil {
		return b.err
	}
	return err
}

// s3Code returns the S3 error code of err, or "".
func s3Code(err error) string {
	if api, ok := errors.AsType[smithy.APIError](err); ok {
		return api.ErrorCode()
	}
	return ""
}
