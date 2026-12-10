package s3

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/caredai/gstor/apps/server/internal/api"
	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/delivery"
	"github.com/caredai/gstor/libs/naming"
	"github.com/caredai/gstor/libs/s3xml"
)

// IcebergTables serves the objects of Iceberg tables: requests to a bucket
// named with the reserved suffix whose location is a table's go to that
// table's warehouse bucket, as the service role only.
type IcebergTables struct {
	// Warehouse returns the warehouse bucket of the table at location, or
	// "" when no table of the tenant is there.
	Warehouse func(ctx context.Context, req *api.Request, location string) (string, error)
	// Backend returns the backend of a warehouse bucket, addressing
	// objects by their keys.
	Backend func(bucket string) core.Backend
	// FullPath locates a table by the bucket and the key's first two
	// segments rather than by the bucket alone.
	FullPath bool
	// DeleteEnabled serves DeleteObject.
	DeleteEnabled bool
}

// location returns the table location a request addresses.
func (t *IcebergTables) location(bucket, key string) string {
	loc := "s3://" + bucket
	if t.FullPath && key != "" {
		parts := strings.Split(key, "/")
		loc += "/" + strings.Join(parts[:min(2, len(parts))], "/")
	}
	return loc
}

// serveIceberg serves a request to a table; it reports false when the
// bucket is no table's.
func (h *Handler) serveIceberg(c *call, form bool) (bool, error) {
	t := h.cfg.Iceberg
	warehouse, err := t.Warehouse(c.r.Context(), c.req, t.location(c.bucket, c.key))
	if err != nil || warehouse == "" {
		return false, err
	}
	if c.principal.Role != core.RoleService {
		return true, core.AccessDenied("Access denied: Invalid role")
	}
	if err := h.route(c, form); err != nil {
		return true, err
	}
	run := h.icebergCommand(c)
	if run == nil {
		c.w.WriteHeader(http.StatusNotFound)
		return true, nil
	}
	return true, run(&icebergCall{call: c, backend: t.Backend(warehouse)})
}

// icebergCall is a request to a table's warehouse.
type icebergCall struct {
	*call
	backend core.Backend
}

func (c *icebergCall) loc() naming.Location { return naming.Location{Key: c.key} }

func (h *Handler) icebergCommand(c *call) func(*icebergCall) error {
	if c.cmd == nil || c.cmd.form {
		return nil
	}
	switch c.cmd.op {
	case core.OpS3GetObject:
		return icebergGet
	case core.OpS3HeadObject:
		return icebergHead
	case core.OpS3Upload:
		return icebergPut
	case core.OpS3DeleteObject:
		if h.cfg.Iceberg.DeleteEnabled {
			return icebergDelete
		}
	case core.OpS3CreateMultipart:
		return icebergCreateMultipart
	case core.OpS3UploadPart:
		return icebergUploadPart
	case core.OpS3CompleteMultipart:
		return icebergCompleteMultipart
	case core.OpS3AbortMultipart:
		return icebergAbortMultipart
	case core.OpS3ListParts:
		return icebergListParts
	case core.OpS3GetAttributes:
		return icebergGetAttributes
	case core.OpS3CopyObject, core.OpS3UploadPartCopy:
		return func(*icebergCall) error { return core.NotSupported("CopyObject on Iceberg buckets") }
	case core.OpS3GetVersioning, core.OpS3PutVersioning:
		return func(*icebergCall) error { return core.VersioningRequiresStandardBucket() }
	case core.OpS3GetLifecycle, core.OpS3PutLifecycle, core.OpS3DeleteLifecycle:
		return func(*icebergCall) error { return core.LifecycleRequiresStandardBucket() }
	}
	return nil
}

func setMetadata(h http.Header, md core.ObjectMetadata) {
	setNonEmpty(h, "Cache-Control", md.CacheControl)
	setNonEmpty(h, "Content-Encoding", md.ContentEncoding)
	setNonEmpty(h, "Content-Type", md.Mimetype)
	setNonEmpty(h, "ETag", md.ETag)
	if md.LastModified != nil {
		h.Set("Last-Modified", md.LastModified.UTC().Format(http.TimeFormat))
	}
}

func icebergHead(c *icebergCall) error {
	md, err := c.backend.Head(c.r.Context(), c.loc())
	if err != nil {
		return err
	}
	setMetadata(c.w.Header(), md)
	c.w.Header().Set("Content-Length", strconv.FormatInt(md.Size, 10))
	c.w.WriteHeader(http.StatusOK)
	return nil
}

func icebergGet(c *icebergCall) error {
	opts := core.GetOptions{Preconditions: delivery.PreconditionsFrom(c.r.Header, c.req.Now())}
	if v := c.r.Header.Get("Range"); v != "" {
		md, err := c.backend.Head(c.r.Context(), c.loc())
		if err != nil {
			return err
		}
		br, err := delivery.ParseRange(v, md.Size)
		if err != nil {
			e := core.InvalidRange().Wrap(err)
			e.Status = http.StatusRequestedRangeNotSatisfiable
			return e
		}
		opts.Range = &br
	}
	obj, err := c.backend.Get(c.r.Context(), c.loc(), opts)
	if err != nil {
		return err
	}
	if obj.Body != nil {
		defer func() { _ = obj.Body.Close() }()
	}
	hd := c.w.Header()
	setMetadata(hd, obj.Metadata)
	if obj.Status == http.StatusNotModified {
		c.w.WriteHeader(http.StatusNotModified)
		return nil
	}
	hd.Set("Content-Length", strconv.FormatInt(obj.Metadata.ContentLength, 10))
	setNonEmpty(hd, "Content-Range", obj.ContentRange)
	c.w.WriteHeader(cmpInt(obj.Status, http.StatusOK))
	if _, err := io.Copy(c.w, obj.Body); err != nil && c.r.Context().Err() == nil {
		c.h.env.Logger.WarnContext(c.r.Context(), "s3 download interrupted", "request_id", c.req.ID, "error", err)
	}
	return nil
}

func (c *icebergCall) putOptions(size int64) core.PutOptions {
	return core.PutOptions{
		ContentType:     cmpOr(c.r.Header.Get("Content-Type"), "application/octet-stream"),
		CacheControl:    cmpOr(c.r.Header.Get("Cache-Control"), "no-cache"),
		ContentEncoding: c.r.Header.Get("Content-Encoding"),
		Size:            size,
	}
}

func icebergPut(c *icebergCall) error {
	if err := c.guardSigned(); err != nil {
		return err
	}
	body, size, err := c.body(false)
	if err != nil {
		return err
	}
	loc := c.loc()
	if strings.HasSuffix(loc.Key, "/") && size == 0 {
		loc.Key += emptyFolderPlaceholder
	}
	md, err := c.backend.Put(c.r.Context(), loc, body, c.putOptions(size))
	if err != nil {
		return err
	}
	c.w.Header().Set("ETag", md.ETag)
	c.w.WriteHeader(http.StatusOK)
	return nil
}

func icebergDelete(c *icebergCall) error {
	res, err := c.backend.Delete(c.r.Context(), c.loc())
	if err != nil {
		return err
	}
	if len(res) == 1 && res[0].Err != nil {
		return res[0].Err
	}
	c.w.WriteHeader(http.StatusNoContent)
	return nil
}

func icebergCreateMultipart(c *icebergCall) error {
	if err := c.guardSigned(); err != nil {
		return err
	}
	opts := c.putOptions(-1)
	opts.CacheControl = c.r.Header.Get("Cache-Control")
	id, err := c.backend.CreateMultipart(c.r.Context(), c.loc(), opts)
	if err != nil {
		return err
	}
	return writeXML(c.w, http.StatusOK, s3xml.InitiateMultipartUploadResult{Bucket: c.bucket, Key: c.key, UploadID: id})
}

func icebergUploadPart(c *icebergCall) error {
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
	etag, err := c.backend.UploadPart(c.r.Context(), c.loc(), c.q.Get("uploadId"), part, body, size)
	if err != nil {
		return err
	}
	c.w.Header().Set("ETag", etag)
	c.w.Header().Set("Access-Control-Expose-Headers", "etag")
	c.w.WriteHeader(http.StatusOK)
	return nil
}

func icebergCompleteMultipart(c *icebergCall) error {
	parts, err := c.completedParts()
	if err != nil {
		return err
	}
	md, err := c.backend.CompleteMultipart(c.r.Context(), c.loc(), c.q.Get("uploadId"), parts)
	if err != nil {
		return err
	}
	return writeXML(c.w, http.StatusOK, s3xml.CompleteMultipartUploadResult{
		Location: c.bucket + "/" + c.key, Bucket: c.bucket, Key: c.key, ETag: md.ETag,
	})
}

func icebergAbortMultipart(c *icebergCall) error {
	if err := c.backend.AbortMultipart(c.r.Context(), c.loc(), c.q.Get("uploadId")); err != nil {
		return err
	}
	c.w.WriteHeader(http.StatusOK)
	return nil
}

func icebergGetAttributes(c *icebergCall) error {
	want, err := c.objectAttributes()
	if err != nil {
		return err
	}
	md, err := c.backend.Head(c.r.Context(), c.loc())
	if err != nil {
		return err
	}
	if md.LastModified != nil {
		c.w.Header().Set("Last-Modified", md.LastModified.UTC().Format(http.TimeFormat))
	}
	return writeXML(c.w, http.StatusOK, attributesResponse(want, md))
}

func icebergListParts(c *icebergCall) error {
	lister, ok := c.backend.(core.PartLister)
	if !ok {
		return core.NotSupported("only S3 driver is supported for this operation")
	}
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
	parts, truncated, err := lister.ListParts(c.r.Context(), c.loc(), uploadID, after, limit)
	if err != nil {
		return err
	}
	return writeXML(c.w, http.StatusOK, partsResult(c.bucket, c.key, uploadID, marker, limit, parts, truncated))
}
