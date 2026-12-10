package s3

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/s3xml"
	"github.com/caredai/gstor/libs/sigv4"
	"github.com/caredai/gstor/libs/storage"
)

func (h *Handler) createMultipart(c *call) error {
	if err := c.guardSigned(); err != nil {
		return err
	}
	u, err := c.service().CreateMultipart(c.r.Context(), storage.CreateMultipartRequest{
		BucketID: c.bucket, Key: c.key, OwnerID: c.owner(),
		ContentType:     c.r.Header.Get("Content-Type"),
		CacheControl:    c.r.Header.Get("Cache-Control"),
		ContentEncoding: c.r.Header.Get("Content-Encoding"),
		UserMetadata:    userMetadata(c.r.Header),
	})
	if err != nil {
		return err
	}
	return writeXML(c.w, http.StatusOK, s3xml.InitiateMultipartUploadResult{Bucket: c.bucket, Key: c.key, UploadID: u.ID})
}

func (c *call) partNumber() (int, error) {
	return c.intParam("partNumber", 1, s3xml.MaxPartNumber, 0)
}

func (h *Handler) uploadPart(c *call) error {
	if err := c.guardSigned(); err != nil {
		return err
	}
	part, err := c.partNumber()
	if err != nil {
		return err
	}
	body, size, err := c.body(true)
	if err != nil {
		return err
	}
	etag, err := c.service().UploadPart(c.r.Context(), c.bucket, c.key, c.q.Get("uploadId"), c.owner(), part, body, size)
	if err != nil {
		return err
	}
	c.w.Header().Set("ETag", etag)
	c.w.Header().Set("Access-Control-Expose-Headers", "etag")
	c.w.WriteHeader(http.StatusOK)
	return nil
}

func (h *Handler) uploadPartCopy(c *call) error {
	if err := c.guardSigned(); err != nil {
		return err
	}
	part, err := c.partNumber()
	if err != nil {
		return err
	}
	srcBucket, srcKey, err := copySource(c.r.Header.Get("X-Amz-Copy-Source"))
	if err != nil {
		return err
	}
	etag, modified, err := c.service().UploadPartCopy(c.r.Context(), storage.CopyPartRequest{
		BucketID: c.bucket, Key: c.key, UploadID: c.q.Get("uploadId"), OwnerID: c.owner(), Part: part,
		SourceBucketID: srcBucket, SourceName: srcKey, Range: c.r.Header.Get("X-Amz-Copy-Source-Range"),
	})
	if err != nil {
		return err
	}
	return writeXML(c.w, http.StatusOK, s3xml.CopyPartResult{ETag: etag, LastModified: s3xml.TimePtr(modified)})
}

// completedParts reads the parts of a CompleteMultipartUpload body.
func (c *call) completedParts() ([]core.CompletedPart, error) {
	var in s3xml.CompleteMultipartUpload
	data, err := io.ReadAll(io.LimitReader(c.r.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(data)) != "" {
		if err := s3xml.Decode(strings.NewReader(string(data)), "CompleteMultipartUpload", &in); err != nil {
			if errors.Is(err, s3xml.ErrInvalidPart) {
				return nil, core.InvalidRequest("Body/CompleteMultipartUpload/Part/PartNumber must be an integer").Wrap(err)
			}
			return nil, malformedXML(err)
		}
	}
	if err := in.Check(); err != nil {
		if errors.Is(err, s3xml.ErrInvalidPartOrder) {
			return nil, core.InvalidPartOrder().Wrap(err)
		}
		return nil, core.InvalidRequest(err.Error()).Wrap(err)
	}
	parts := make([]core.CompletedPart, 0, len(in.Parts))
	for _, p := range in.Parts {
		parts = append(parts, core.CompletedPart{PartNumber: *p.PartNumber, ETag: *p.ETag})
	}
	return parts, nil
}

func (h *Handler) completeMultipart(c *call) error {
	createOnly, err := c.createOnly()
	if err != nil {
		return err
	}
	parts, err := c.completedParts()
	if err != nil {
		return err
	}
	o, err := c.service().CompleteMultipart(c.r.Context(), storage.CompleteRequest{
		BucketID: c.bucket, Key: c.key, UploadID: c.q.Get("uploadId"), OwnerID: c.owner(),
		Parts: parts, CreateOnly: createOnly,
	})
	if err != nil {
		return asPreconditionFailed(err)
	}
	return writeXML(c.w, http.StatusOK, s3xml.CompleteMultipartUploadResult{
		Location: c.bucket + "/" + c.key, Bucket: c.bucket, Key: c.key, ETag: metadata(o).ETag,
	})
}

func (h *Handler) abortMultipart(c *call) error {
	if err := c.service().AbortMultipart(c.r.Context(), c.bucket, c.key, c.q.Get("uploadId"), c.owner()); err != nil {
		return err
	}
	c.w.WriteHeader(http.StatusOK)
	return nil
}

var partMarkerPattern = regexp.MustCompile(`^(0|[1-9]\d{0,3}|10000)$`)

func (h *Handler) listParts(c *call) error {
	limit, err := c.intParam("max-parts", 1, 1000, 1000)
	if err != nil {
		return err
	}
	after := 0
	var marker *int
	if v := c.q.Get("part-number-marker"); c.q.Has("part-number-marker") {
		if !partMarkerPattern.MatchString(v) {
			return core.InvalidRequest("Querystring, part-number-marker must match pattern")
		}
		after, _ = strconv.Atoi(v)
		marker = &after
	}
	uploadID := c.q.Get("uploadId")
	parts, truncated, err := c.service().ListParts(c.r.Context(), c.bucket, c.key, uploadID, after, limit)
	if err != nil {
		return err
	}
	return writeXML(c.w, http.StatusOK, partsResult(c.bucket, c.key, uploadID, marker, limit, parts, truncated))
}

// partsResult answers ListParts.
func partsResult(bucket, key, uploadID string, marker *int, limit int, parts []core.Part, truncated bool) s3xml.ListPartsResult {
	out := s3xml.ListPartsResult{
		Bucket: bucket, Key: key, UploadID: uploadID, PartNumberMarker: marker,
		MaxParts: limit, IsTruncated: truncated, Parts: []s3xml.Part{},
	}
	for _, p := range parts {
		out.Parts = append(out.Parts, s3xml.Part{PartNumber: p.PartNumber, Size: p.Size, LastModified: s3xml.TimePtr(p.CreatedAt), ETag: p.ETag})
	}
	if truncated && len(parts) > 0 {
		next := parts[len(parts)-1].PartNumber
		out.NextPartNumberMarker = &next
	}
	return out
}

func (h *Handler) listMultipartUploads(c *call) error {
	enc, err := c.encodingType()
	if err != nil {
		return err
	}
	limit, err := c.intParam("max-uploads", 1, 1000, 1000)
	if err != nil {
		return err
	}
	keyMarker, idMarker := c.optional("key-marker"), c.optional("upload-id-marker")
	page, err := c.service().ListMultipartUploads(c.r.Context(), c.bucket, core.MultipartListOptions{
		Prefix: c.q.Get("prefix"), Delimiter: c.q.Get("delimiter"), KeyMarker: deref(keyMarker),
		UploadIDMarker: deref(idMarker), Limit: limit,
	})
	if err != nil {
		return err
	}
	out := s3xml.ListMultipartUploadsResult{
		Bucket: c.bucket, Prefix: s3xml.EncodeKey(c.q.Get("prefix"), enc), KeyMarker: s3xml.EncodeKeyPtr(keyMarker, enc),
		UploadIDMarker: idMarker, NextKeyMarker: s3xml.EncodeKey(page.NextKeyMarker, enc), NextUploadIDMarker: page.NextUploadID,
		IsTruncated: page.Truncated, MaxUploads: limit, Delimiter: s3xml.EncodeKeyPtr(c.optional("delimiter"), enc),
		EncodingType: enc, Uploads: []s3xml.Upload{}, CommonPrefixes: []s3xml.CommonPrefix{},
	}
	for _, u := range page.Uploads {
		out.Uploads = append(out.Uploads, s3xml.Upload{
			Key: s3xml.EncodeKey(u.Key, enc), Initiated: s3xml.TimePtr(u.CreatedAt), UploadID: u.ID, StorageClass: s3xml.StorageClassStandard,
		})
	}
	for _, p := range page.CommonPrefixes {
		out.CommonPrefixes = append(out.CommonPrefixes, s3xml.CommonPrefix{Prefix: s3xml.EncodeKey(p, enc)})
	}
	return writeXML(c.w, http.StatusOK, out)
}

// Form upload limits.
const (
	maxFormFields    = 20
	maxFormFieldSize = 1 << 20
)

// postObject is a browser upload: a multipart form whose fields carry a
// signed POST policy, followed by the file.
func (h *Handler) postObject(c *call) error {
	_, params, err := mime.ParseMediaType(c.r.Header.Get("Content-Type"))
	if err != nil || params["boundary"] == "" {
		return core.InvalidRequest("Invalid multipart form")
	}
	mr, err := c.r.MultipartReader()
	if err != nil {
		return core.InvalidRequest("Invalid multipart form").Wrap(err)
	}
	var fields []sigv4.FormField
	values := map[string]string{}
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return core.InvalidRequest("The form has no file")
		}
		if err != nil {
			return core.InvalidRequest("Invalid multipart form").Wrap(err)
		}
		if p.FileName() != "" || p.FormName() == "file" {
			defer func() { _ = p.Close() }()
			return h.postFile(c, fields, values, p)
		}
		if len(fields) == maxFormFields {
			return core.InvalidRequest("Too many form fields")
		}
		v, err := io.ReadAll(io.LimitReader(p, maxFormFieldSize+1))
		if err != nil {
			return err
		}
		if len(v) > maxFormFieldSize {
			return core.InvalidRequest("Form field " + p.FormName() + " is too large")
		}
		fields = append(fields, sigv4.FormField{Name: p.FormName(), Value: string(v)})
		values[strings.ToLower(p.FormName())] = string(v)
	}
}

func (h *Handler) postFile(c *call, fields []sigv4.FormField, values map[string]string, file io.Reader) error {
	sig, err := sigv4.ParseForm(fields)
	if err != nil {
		return err
	}
	if err := h.verify(c, sig, c.bucket); err != nil {
		return err
	}
	key := values["key"]
	if key == "" {
		return core.MissingParameter("key")
	}
	md := map[string]any{}
	for k, v := range values {
		if name, ok := strings.CutPrefix(k, "x-amz-meta-"); ok {
			md[name] = v
		}
	}
	body, size := file, int64(-1)
	var lo int64
	if c.match.Policy != nil {
		min, max, ok, err := c.match.Policy.ContentLengthRange()
		if err != nil {
			return err
		}
		if ok {
			lo = min
			body = &limitReader{r: file, n: max}
		}
	}
	counted := &countReader{r: body}
	up, err := c.service().Upload(c.r.Context(), storage.UploadRequest{
		BucketID: c.bucket, Name: key, OwnerID: c.owner(), Upsert: true, Body: counted, Size: size,
		ContentType:     cmpOr(values["content-type"], "application/octet-stream"),
		CacheControl:    cmpOr(values["cache-control"], "no-cache"),
		ContentEncoding: values["content-encoding"],
		UserMetadata:    md,
		UploadType:      core.UploadS3,
	})
	if err != nil {
		return err
	}
	if counted.n < lo {
		_, _ = c.req.Super(c.cmd.op).Delete(c.r.Context(), c.bucket, storage.DeleteTarget{Name: key, Version: up.Object.Version}, "")
		return core.EntityTooSmall("object", strconv.FormatInt(lo, 10))
	}
	if up.Object.Metadata != nil {
		c.w.Header().Set("ETag", up.Object.Metadata.ETag)
	}
	c.w.WriteHeader(http.StatusOK)
	return nil
}

// limitReader fails once more than n bytes are read.
type limitReader struct {
	r io.Reader
	n int64
}

func (l *limitReader) Read(p []byte) (int, error) {
	k, err := l.r.Read(p)
	l.n -= int64(k)
	if l.n < 0 {
		return k, core.EntityTooLarge("object", "the policy's content-length-range")
	}
	return k, err
}

type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	k, err := c.r.Read(p)
	c.n += int64(k)
	return k, err
}
