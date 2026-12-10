package s3

import (
	"bytes"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/delivery"
	"github.com/caredai/gstor/libs/listing"
	"github.com/caredai/gstor/libs/s3xml"
	"github.com/caredai/gstor/libs/storage"
)

// maxKeys is the largest list page.
const maxKeys = 1000

// emptyFolderPlaceholder is appended to an empty key ending in "/".
const emptyFolderPlaceholder = ".emptyFolderPlaceholder"

// versionNotSupported refuses a version-addressed request: acting on the
// current version instead would serve or delete the wrong data.
func (c *call) versionNotSupported() error {
	if c.q.Get("versionId") != "" {
		return core.NotSupported("S3 object versioning (versionId)")
	}
	return nil
}

// encodingType returns the list encoding type, which may only be url.
func (c *call) encodingType() (string, error) {
	if !c.q.Has("encoding-type") {
		return "", nil
	}
	if e := c.q.Get("encoding-type"); e != s3xml.EncodingURL {
		return "", core.InvalidRequest("Querystring, encoding-type must be equal to one of the allowed values")
	}
	return s3xml.EncodingURL, nil
}

// optional returns a query parameter, or nil when absent.
func (c *call) optional(name string) *string {
	if !c.q.Has(name) {
		return nil
	}
	v := c.q.Get(name)
	return &v
}

// list runs one S3 listing page.
func (c *call) list(prefix *string, startAfter, token string, limit int) (listing.Page[core.Object], error) {
	if limit == 0 {
		_, err := c.service().GetBucket(c.r.Context(), c.bucket)
		return listing.Page[core.Object]{}, err
	}
	return c.service().List(c.r.Context(), c.bucket, listing.Request{
		Prefix: prefix, Delimiter: c.q.Get("delimiter"), Token: token, StartAfter: startAfter, MaxKeys: limit, S3: true,
	})
}

func contents(p listing.Page[core.Object], enc string) ([]s3xml.Object, []s3xml.CommonPrefix) {
	objects := make([]s3xml.Object, 0, len(p.Objects))
	for _, e := range p.Objects {
		md := e.Item.Metadata
		if md == nil {
			md = &core.ObjectMetadata{}
		}
		objects = append(objects, s3xml.Object{
			Key: s3xml.EncodeKey(e.Item.Name, enc), LastModified: s3xml.TimePtr(e.Item.UpdatedAt),
			ETag: md.ETag, Size: md.Size, StorageClass: s3xml.StorageClassStandard,
		})
	}
	prefixes := make([]s3xml.CommonPrefix, 0, len(p.Folders))
	for _, f := range p.Folders {
		prefixes = append(prefixes, s3xml.CommonPrefix{Prefix: s3xml.EncodeKey(f.Folder, enc)})
	}
	return objects, prefixes
}

func (h *Handler) listObjectsV2(c *call) error {
	enc, err := c.encodingType()
	if err != nil {
		return err
	}
	limit, err := c.intParam("max-keys", 0, 1<<31-1, maxKeys)
	if err != nil {
		return err
	}
	limit = min(limit, maxKeys)
	prefix := c.optional("prefix")
	token, startAfter := c.optional("continuation-token"), c.optional("start-after")
	page, err := c.list(prefix, deref(startAfter), deref(token), limit)
	if err != nil {
		return err
	}
	objects, prefixes := contents(page, enc)
	out := s3xml.ListBucketResultV2{
		Name: c.bucket, Prefix: s3xml.EncodeKey(deref(prefix), enc), ContinuationToken: token,
		StartAfter: s3xml.EncodeKeyPtr(startAfter, enc), Contents: objects, IsTruncated: page.HasNext,
		MaxKeys: limit, Delimiter: s3xml.EncodeKeyPtr(c.optional("delimiter"), enc), EncodingType: enc,
		KeyCount: len(objects) + len(prefixes), CommonPrefixes: prefixes, NextContinuationToken: page.NextToken,
	}
	return writeXML(c.w, http.StatusOK, out)
}

func (h *Handler) listObjectsV1(c *call) error {
	enc, err := c.encodingType()
	if err != nil {
		return err
	}
	limit, err := c.intParam("max-keys", 0, 1<<31-1, maxKeys)
	if err != nil {
		return err
	}
	limit = min(limit, maxKeys)
	prefix, marker := c.optional("prefix"), c.optional("marker")
	page, err := c.list(prefix, deref(marker), "", limit)
	if err != nil {
		return err
	}
	objects, prefixes := contents(page, enc)
	out := s3xml.ListBucketResultV1{
		Name: c.bucket, Prefix: s3xml.EncodeKey(deref(prefix), enc), Delimiter: s3xml.EncodeKeyPtr(c.optional("delimiter"), enc),
		Marker: s3xml.EncodeKeyPtr(marker, enc), MaxKeys: limit, IsTruncated: page.HasNext,
		Contents: objects, CommonPrefixes: prefixes, EncodingType: enc,
	}
	if page.HasNext && c.q.Get("delimiter") != "" {
		out.NextMarker = page.NextKey
	}
	return writeXML(c.w, http.StatusOK, out)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// userMetadata collects the x-amz-meta-* headers.
func userMetadata(h http.Header) map[string]any {
	var md map[string]any
	for k, v := range h {
		name := strings.ToLower(k)
		if key, ok := strings.CutPrefix(name, "x-amz-meta-"); ok {
			if md == nil {
				md = map[string]any{}
			}
			md[key] = strings.Join(v, ",")
		}
	}
	return md
}

// writeUserMetadata writes user metadata as x-amz-meta-* headers, counting
// the values a header cannot carry in x-amz-missing-meta.
func writeUserMetadata(h http.Header, md map[string]any) {
	missing := 0
	for _, k := range slices.Sorted(maps.Keys(md)) {
		s, ok := md[k].(string)
		name := "X-Amz-Meta-" + k
		if prev := h.Get(name); ok && prev != "" {
			s = prev + "," + s
		}
		if !ok || k == "" || !validHeaderName(name) || !validHeaderValue(s) {
			missing++
			continue
		}
		h.Set(name, s)
	}
	if missing > 0 {
		h.Set("X-Amz-Missing-Meta", strconv.Itoa(missing))
	}
}

func validHeaderValue(s string) bool {
	if len(s) > maxHeaderLen {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < 0x20 && c != '\t') || c > 0x7e {
			return false
		}
	}
	return true
}

// maxHeaderLen bounds the name and the value of a metadata header.
const maxHeaderLen = 8 << 10

// validHeaderName reports whether s is an HTTP token of at most
// maxHeaderLen bytes.
func validHeaderName(s string) bool {
	if s == "" || len(s) > maxHeaderLen {
		return false
	}
	for i := range len(s) {
		if !tokenChar(s[i]) {
			return false
		}
	}
	return true
}

// tokenChar reports whether c may appear in an HTTP token.
func tokenChar(c byte) bool {
	switch {
	case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		return true
	}
	return strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
}

// createOnly reports a write conditioned on If-None-Match: *, the only
// condition S3 accepts on writes.
func (c *call) createOnly() (bool, error) {
	v, ok := c.r.Header["If-None-Match"]
	if !ok {
		return false, nil
	}
	if len(v) != 1 || v[0] != "*" {
		return false, core.InvalidArgument("If-None-Match only accepts * on writes")
	}
	return true, nil
}

// asPreconditionFailed reports a create-only write over a live object.
func asPreconditionFailed(err error) error {
	if core.HasCode(err, core.CodeKeyAlreadyExists) {
		return core.PreconditionFailed().Wrap(err)
	}
	return err
}

func (h *Handler) putObject(c *call) error {
	if err := c.guardSigned(); err != nil {
		return err
	}
	createOnly, err := c.createOnly()
	if err != nil {
		return err
	}
	body, size, err := c.body(false)
	if err != nil {
		return err
	}
	key := c.key
	if strings.HasSuffix(key, "/") && size == 0 {
		key += emptyFolderPlaceholder
	}
	up, err := c.service().Upload(c.r.Context(), storage.UploadRequest{
		BucketID: c.bucket, Name: key, OwnerID: c.owner(), Upsert: !createOnly, Body: body, Size: size,
		ContentType:     cmpOr(c.r.Header.Get("Content-Type"), "application/octet-stream"),
		CacheControl:    cmpOr(c.r.Header.Get("Cache-Control"), "no-cache"),
		ContentEncoding: c.r.Header.Get("Content-Encoding"),
		UserMetadata:    userMetadata(c.r.Header),
		UploadType:      core.UploadS3,
	})
	if err != nil {
		return asPreconditionFailed(err)
	}
	if up.Object.Metadata != nil {
		c.w.Header().Set("ETag", up.Object.Metadata.ETag)
	}
	c.w.WriteHeader(http.StatusOK)
	return nil
}

func cmpOr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// copySource parses x-amz-copy-source: "[/]bucket/key", URL-encoded.
func copySource(v string) (bucket, key string, err error) {
	if strings.Contains(v, "?versionId=") {
		return "", "", core.NotSupported("S3 object versioning (versionId)")
	}
	segs := strings.Split(v, "/")
	for i, s := range segs {
		if d, err := url.PathUnescape(s); err == nil {
			segs[i] = d
		}
	}
	src := strings.TrimPrefix(strings.Join(segs, "/"), "/")
	bucket, key, _ = strings.Cut(src, "/")
	if bucket == "" {
		return "", "", core.InvalidBucketName("")
	}
	if key == "" {
		return "", "", core.MissingParameter("CopySource")
	}
	return bucket, key, nil
}

// copyConditions reads the x-amz-copy-source-if-* headers.
func (c *call) copyConditions() delivery.Preconditions {
	h := http.Header{}
	for _, n := range []string{"Match", "None-Match", "Modified-Since", "Unmodified-Since"} {
		if v := c.r.Header.Get("X-Amz-Copy-Source-If-" + n); v != "" {
			h.Set("If-"+n, v)
		}
	}
	return delivery.PreconditionsFrom(h, c.req.Now())
}

func (h *Handler) copyObject(c *call) error {
	if err := c.guardSigned(); err != nil {
		return err
	}
	srcBucket, srcKey, err := copySource(c.r.Header.Get("X-Amz-Copy-Source"))
	if err != nil {
		return err
	}
	// A present but empty directive is invalid, not the default.
	directive := "COPY"
	if v, ok := c.r.Header["X-Amz-Metadata-Directive"]; ok {
		directive = strings.Join(v, ",")
	}
	if directive != "COPY" && directive != "REPLACE" {
		return core.InvalidRequest("Headers, x-amz-metadata-directive must be equal to one of the allowed values")
	}
	r := storage.CopyRequest{
		BucketID: srcBucket, Name: srcKey, DestBucketID: c.bucket, DestName: c.key, OwnerID: c.owner(),
		Upsert: true, Conditions: c.copyConditions(), UploadType: core.UploadS3, CopyMetadata: directive == "COPY",
	}
	if !r.CopyMetadata {
		for _, f := range []struct {
			header string
			dst    **string
		}{{"Content-Type", &r.ContentType}, {"Cache-Control", &r.CacheControl}, {"Content-Encoding", &r.ContentEncoding}} {
			if v := c.r.Header.Get(f.header); v != "" {
				*f.dst = &v
			}
		}
		r.UserMetadata = userMetadata(c.r.Header)
	}
	res, err := c.service().Copy(c.r.Context(), r)
	if err != nil {
		return err
	}
	out := s3xml.CopyObjectResult{LastModified: s3xml.TimePtr(res.Object.UpdatedAt)}
	if res.Object.Metadata != nil {
		out.ETag = res.Object.Metadata.ETag
	}
	return writeXML(c.w, http.StatusOK, out)
}

func (h *Handler) headObject(c *call) error {
	if err := c.versionNotSupported(); err != nil {
		return err
	}
	o, err := c.service().FindObject(c.r.Context(), c.bucket, c.key, "")
	if err != nil {
		return err
	}
	md := metadata(o)
	hd := c.w.Header()
	hd.Set("Created-At", o.CreatedAt.UTC().Format(http.TimeFormat))
	setNonEmpty(hd, "Cache-Control", md.CacheControl)
	setNonEmpty(hd, "Content-Encoding", md.ContentEncoding)
	hd.Set("Content-Length", strconv.FormatInt(md.Size, 10))
	setNonEmpty(hd, "Content-Type", md.Mimetype)
	setNonEmpty(hd, "ETag", md.ETag)
	hd.Set("Last-Modified", lastModified(o, md).Format(http.TimeFormat))
	writeUserMetadata(hd, o.UserMetadata)
	c.w.WriteHeader(http.StatusOK)
	return nil
}

func metadata(o core.Object) core.ObjectMetadata {
	if o.Metadata == nil {
		return core.ObjectMetadata{}
	}
	return *o.Metadata
}

func lastModified(o core.Object, md core.ObjectMetadata) time.Time {
	if md.LastModified != nil {
		return md.LastModified.UTC()
	}
	return o.UpdatedAt.UTC()
}

func setNonEmpty(h http.Header, name, v string) {
	if v != "" {
		h.Set(name, v)
	}
}

// responseOverrides are the GetObject query parameters that replace
// response headers.
var responseOverrides = []struct{ param, header string }{
	{"response-content-disposition", "Content-Disposition"},
	{"response-content-type", "Content-Type"},
	{"response-content-encoding", "Content-Encoding"},
	{"response-content-language", "Content-Language"},
	{"response-cache-control", "Cache-Control"},
	{"response-expires", "Expires"},
}

func (h *Handler) getObject(c *call) error {
	if err := c.versionNotSupported(); err != nil {
		return err
	}
	if v := c.q.Get("response-expires"); v != "" {
		if _, err := http.ParseTime(v); err != nil {
			if _, err := time.Parse(time.RFC3339, v); err != nil {
				return core.InvalidParameter("response-expires", "Invalid response-expires date")
			}
		}
	}
	s := c.service()
	o, err := s.FindObject(c.r.Context(), c.bucket, c.key, "")
	if err != nil {
		return err
	}
	md := metadata(o)
	opts := core.GetOptions{Preconditions: delivery.PreconditionsFrom(c.r.Header, c.req.Now())}
	if v := c.r.Header.Get("Range"); v != "" {
		br, err := delivery.ParseRange(v, md.Size)
		if err != nil {
			e := core.InvalidRange().Wrap(err)
			e.Status = http.StatusRequestedRangeNotSatisfiable
			return e
		}
		opts.Range = &br
	}
	obj, err := s.Open(c.r.Context(), o, opts)
	if err != nil {
		return err
	}
	if obj.Body != nil {
		defer func() { _ = obj.Body.Close() }()
	}
	got := obj.Metadata
	hd := c.w.Header()
	setNonEmpty(hd, "Cache-Control", cmpOr(got.CacheControl, md.CacheControl))
	setNonEmpty(hd, "Content-Encoding", cmpOr(got.ContentEncoding, md.ContentEncoding))
	setNonEmpty(hd, "ETag", cmpOr(got.ETag, md.ETag))
	hd.Set("Last-Modified", lastModified(o, md).Format(http.TimeFormat))
	if obj.Status == http.StatusNotModified {
		c.w.WriteHeader(http.StatusNotModified)
		return nil
	}
	hd.Set("Content-Length", strconv.FormatInt(got.ContentLength, 10))
	setNonEmpty(hd, "Content-Range", obj.ContentRange)
	setNonEmpty(hd, "Content-Type", cmpOr(got.Mimetype, md.Mimetype))
	writeUserMetadata(hd, o.UserMetadata)
	for _, ov := range responseOverrides {
		if v := c.q.Get(ov.param); v != "" && validHeaderValue(v) {
			hd.Set(ov.header, v)
		}
	}
	status := cmpInt(obj.Status, http.StatusOK)
	c.w.WriteHeader(status)
	if _, err := io.Copy(c.w, obj.Body); err != nil && c.r.Context().Err() == nil {
		h.env.Logger.WarnContext(c.r.Context(), "s3 download interrupted", "request_id", c.req.ID, "error", err)
	}
	return nil
}

func cmpInt(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

func (h *Handler) deleteObject(c *call) error {
	if err := c.versionNotSupported(); err != nil {
		return err
	}
	_, err := c.service().Delete(c.r.Context(), c.bucket, storage.DeleteTarget{Name: c.key}, c.owner())
	if err != nil && !core.HasCode(err, core.CodeNoSuchKey) {
		return err
	}
	c.w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *Handler) deleteObjects(c *call) error {
	var in s3xml.Delete
	data, err := c.readBody(4 << 20)
	if err != nil {
		return err
	}
	if err := s3xml.Decode(bytes.NewReader(data), "Delete", &in); err != nil {
		return malformedXML(err)
	}
	if len(in.Objects) == 0 {
		return core.InvalidRequest("Body, Delete, Object must NOT have fewer than 1 items")
	}
	targets := make([]storage.DeleteTarget, 0, len(in.Objects))
	for _, o := range in.Objects {
		if o.VersionID != nil && *o.VersionID != "" {
			return core.NotSupported("S3 object versioning (versionId)")
		}
		if o.Key == nil {
			return core.InvalidRequest("Body, Delete, Object must have required property 'Key'")
		}
		targets = append(targets, storage.DeleteTarget{Name: *o.Key})
	}
	ctx := c.r.Context()
	deleted, err := c.service().DeleteMany(ctx, c.bucket, targets, c.owner())
	if err != nil {
		return err
	}
	done := make(map[string]bool, len(deleted))
	for _, d := range deleted {
		done[d.Object.Name] = true
	}
	out := s3xml.DeleteResult{}
	super := c.req.Super(c.cmd.op)
	seen := map[string]bool{}
	for _, t := range targets {
		if seen[t.Name] {
			continue
		}
		seen[t.Name] = true
		if !done[t.Name] {
			// A key that is still there was refused by a policy.
			if _, err := super.FindObject(ctx, c.bucket, t.Name, ""); err == nil {
				out.Errors = append(out.Errors, s3xml.DeleteError{Key: &t.Name, Code: string(core.CodeAccessDenied), Message: "Access Denied"})
				continue
			}
		}
		if !in.Quiet {
			out.Deleted = append(out.Deleted, s3xml.DeletedObject{Key: t.Name})
		}
	}
	return writeXML(c.w, http.StatusOK, out)
}

// objectAttributes are the attributes GetObjectAttributes accepts.
var objectAttributes = []string{"ETag", "ObjectSize", "StorageClass", "Checksum", "ObjectParts"}

// objectAttributes reads the attributes a GetObjectAttributes request asks
// for.
func (c *call) objectAttributes() (map[string]bool, error) {
	if err := c.guardSigned("x-amz-object-attributes"); err != nil {
		return nil, err
	}
	if err := c.versionNotSupported(); err != nil {
		return nil, err
	}
	// The list comes comma-separated, in one header line or several.
	want := map[string]bool{}
	for _, line := range c.r.Header.Values("X-Amz-Object-Attributes") {
		for a := range strings.SplitSeq(line, ",") {
			a = strings.TrimSpace(a)
			if !slices.Contains(objectAttributes, a) {
				return nil, core.InvalidArgument("Invalid attribute name specified: " + a)
			}
			want[a] = true
		}
	}
	if len(want) == 0 {
		return nil, core.MissingParameter("x-amz-object-attributes")
	}
	return want, nil
}

// attributesResponse answers GetObjectAttributes for an object of md.
func attributesResponse(want map[string]bool, md core.ObjectMetadata) s3xml.GetObjectAttributesResponse {
	out := s3xml.GetObjectAttributesResponse{}
	if want["ETag"] {
		e := strings.Trim(md.ETag, `"`)
		out.ETag = &e
	}
	if want["StorageClass"] {
		out.StorageClass = s3xml.StorageClassStandard
	}
	if want["ObjectSize"] {
		out.ObjectSize = &md.Size
	}
	return out
}

func (h *Handler) getObjectAttributes(c *call) error {
	want, err := c.objectAttributes()
	if err != nil {
		return err
	}
	o, err := c.service().FindObject(c.r.Context(), c.bucket, c.key, "")
	if err != nil {
		return err
	}
	md := metadata(o)
	out := attributesResponse(want, md)
	c.w.Header().Set("Last-Modified", lastModified(o, md).Format(http.TimeFormat))
	if o.IsVersioned {
		c.w.Header().Set("X-Amz-Version-Id", o.Version)
	}
	return writeXML(c.w, http.StatusOK, out)
}

func (h *Handler) getObjectTagging(c *call) error {
	if err := c.versionNotSupported(); err != nil {
		return err
	}
	if _, err := c.service().FindObject(c.r.Context(), c.bucket, c.key, ""); err != nil {
		return err
	}
	return writeXML(c.w, http.StatusOK, s3xml.Tagging{})
}
