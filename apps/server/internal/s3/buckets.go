package s3

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/lifecycle"
	"github.com/caredai/gstor/libs/listing"
	"github.com/caredai/gstor/libs/s3xml"
	"github.com/caredai/gstor/libs/storage"
)

// maxBucketsPage bounds ListBuckets once it pages.
const maxBucketsPage = 10000

// intParam parses an integer query parameter within [lo, hi]; absent gives
// def.
func (c *call) intParam(name string, lo, hi, def int) (int, error) {
	if !c.q.Has(name) {
		return def, nil
	}
	n, err := strconv.Atoi(c.q.Get(name))
	if err != nil {
		return 0, core.InvalidRequest("Querystring, " + name + " must be integer")
	}
	if n < lo {
		return 0, core.InvalidRequest("Querystring, " + name + " must be >= " + strconv.Itoa(lo))
	}
	if n > hi {
		return 0, core.InvalidRequest("Querystring, " + name + " must be <= " + strconv.Itoa(hi))
	}
	return n, nil
}

func (h *Handler) listBuckets(c *call) error {
	limit, err := c.intParam("max-buckets", 1, maxBucketsPage, 0)
	if err != nil {
		return err
	}
	opts := core.BucketListOptions{Types: []core.BucketType{core.BucketStandard}}
	var prefix *string
	if c.q.Has("prefix") {
		p := c.q.Get("prefix")
		if strings.ContainsRune(p, 0) {
			return core.InvalidParameter("prefix", "prefix must not contain NUL")
		}
		prefix, opts.Prefix = &p, &p
	}
	if tok := c.q.Get("continuation-token"); tok != "" {
		after, err := listing.DecodeBucketToken(tok)
		if len(tok) > 1024 || err != nil {
			return core.InvalidParameter("continuation-token", "Invalid continuation token")
		}
		opts.StartAfter = after
	}
	if limit == 0 && (prefix != nil || opts.StartAfter != "") {
		limit = maxBucketsPage
	}
	if limit > 0 {
		opts.Limit = limit + 1
	}
	buckets, err := c.service().ListBuckets(c.r.Context(), opts)
	if err != nil {
		return err
	}
	out := s3xml.ListAllMyBucketsResult{Prefix: prefix, Buckets: []s3xml.Bucket{}}
	if limit > 0 && len(buckets) > limit {
		buckets = buckets[:limit]
		out.ContinuationToken = listing.EncodeBucketToken(buckets[limit-1].Name)
	}
	for _, b := range buckets {
		out.Buckets = append(out.Buckets, s3xml.Bucket{Name: b.Name, CreationDate: s3xml.TimePtr(b.CreatedAt)})
	}
	return writeXML(c.w, http.StatusOK, out)
}

func (h *Handler) createBucket(c *call) error {
	if err := c.guardSigned("x-amz-acl"); err != nil {
		return err
	}
	_, err := c.service().CreateBucket(c.r.Context(), storage.CreateBucketRequest{
		ID: c.bucket, Name: c.bucket, OwnerID: c.owner(),
		Public: c.r.Header.Get("X-Amz-Acl") == "public-read",
	})
	if err != nil {
		if core.HasCode(err, core.CodeBucketAlreadyExists) || core.HasCode(err, core.CodeResourceAlreadyExists) {
			return core.BucketAlreadyOwnedByYou(c.bucket).Wrap(err)
		}
		return err
	}
	c.w.Header().Set("Location", "/"+c.bucket)
	c.w.WriteHeader(http.StatusOK)
	return nil
}

func (h *Handler) deleteBucket(c *call) error {
	if err := c.service().DeleteBucket(c.r.Context(), c.bucket); err != nil {
		return err
	}
	c.w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *Handler) headBucket(c *call) error {
	if _, err := c.service().GetBucket(c.r.Context(), c.bucket); err != nil {
		return err
	}
	c.w.Header().Set("X-Amz-Bucket-Region", h.cfg.Region)
	c.w.WriteHeader(http.StatusOK)
	return nil
}

func (h *Handler) getLocation(c *call) error {
	if _, err := c.service().GetBucket(c.r.Context(), c.bucket); err != nil {
		return err
	}
	return writeXML(c.w, http.StatusOK, s3xml.LocationConstraint{Region: h.cfg.Region})
}

func (h *Handler) getVersioning(c *call) error {
	b, err := c.service().GetBucket(c.r.Context(), c.bucket)
	if err != nil {
		return err
	}
	var out s3xml.VersioningConfiguration
	switch b.Versioning {
	case core.VersioningEnabled:
		out.Status = s3xml.VersioningEnabled
	case core.VersioningSuspended:
		out.Status = s3xml.VersioningSuspended
	}
	return writeXML(c.w, http.StatusOK, out)
}

func (h *Handler) putVersioning(c *call) error {
	var in s3xml.VersioningRequest
	if err := s3xml.Decode(c.r.Body, "VersioningConfiguration", &in); err != nil {
		return core.MalformedXML("The XML you provided was not well-formed or did not validate against our published schema").Wrap(err)
	}
	status, verr := in.Check()
	switch verr {
	case s3xml.VersioningMalformed:
		return core.MalformedXML("The XML you provided was not well-formed or did not validate against our published schema")
	case s3xml.VersioningMfaDelete:
		return core.NotSupported("MFA Delete")
	case s3xml.VersioningMissingStatus:
		return core.IllegalVersioningConfiguration("The Versioning element must be specified")
	}
	v := core.VersioningSuspended
	if status == s3xml.VersioningEnabled {
		v = core.VersioningEnabled
	}
	if _, err := c.service().UpdateBucket(c.r.Context(), c.bucket, storage.UpdateBucketRequest{Versioning: &v}); err != nil {
		return err
	}
	c.w.WriteHeader(http.StatusOK)
	return nil
}

func (h *Handler) getLifecycle(c *call) error {
	cfg, err := c.service().GetLifecycle(c.r.Context(), c.bucket)
	if err != nil {
		return err
	}
	if cfg == nil {
		return core.NoSuchLifecycleConfiguration(c.bucket)
	}
	c.w.Header().Set("Content-Type", s3xml.ContentType)
	c.w.WriteHeader(http.StatusOK)
	_, _ = c.w.Write(lifecycle.MarshalS3(*cfg))
	return nil
}

func (h *Handler) putLifecycle(c *call) error {
	data, err := io.ReadAll(io.LimitReader(c.r.Body, 1<<20))
	if err != nil {
		return err
	}
	cfg, err := lifecycle.ParseS3(bytes.NewReader(data))
	if err != nil {
		return lifecycleError(err)
	}
	if err := c.service().PutLifecycle(c.r.Context(), c.bucket, cfg); err != nil {
		return lifecycleError(err)
	}
	c.w.WriteHeader(http.StatusOK)
	return nil
}

func (h *Handler) deleteLifecycle(c *call) error {
	if err := c.service().DeleteLifecycle(c.r.Context(), c.bucket); err != nil {
		return err
	}
	c.w.WriteHeader(http.StatusNoContent)
	return nil
}

// lifecycleError converts a lifecycle validation error.
func lifecycleError(err error) error {
	ve, ok := errors.AsType[*lifecycle.ValidationError](err)
	if !ok {
		return err
	}
	switch ve.Category {
	case lifecycle.CategoryMalformedXML:
		return core.MalformedXML(ve.Message).Wrap(err)
	case lifecycle.CategoryInvalidArgument:
		return core.InvalidArgument(ve.Message).Wrap(err)
	}
	return core.InvalidRequest(ve.Message).Wrap(err)
}
