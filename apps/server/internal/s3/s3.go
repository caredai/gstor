package s3

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/caredai/gstor/apps/server/internal/api"
	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/s3xml"
	"github.com/caredai/gstor/libs/sigv4"
	"github.com/caredai/gstor/libs/storage"
)

// Config holds the S3 protocol settings.
type Config struct {
	// Prefix is the path the protocol is mounted at, such as "/s3".
	Prefix string
	// Region is the server's region.
	Region string
	// EnforceRegion refuses signatures scoped to another region.
	EnforceRegion bool
	// PublicHost, when set, is the host signatures are computed for.
	PublicHost string
	// AllowForwarded takes the signed host from the Forwarded header.
	AllowForwarded bool
	// ForwardedHostHeader is a non-standard header carrying the client's
	// host.
	ForwardedHostHeader string
	// Iceberg serves the objects of Iceberg tables; nil serves none.
	Iceberg *IcebergTables
}

// Handler serves the S3 protocol.
type Handler struct {
	env *api.Env
	cfg Config
}

// New returns the S3 protocol handler.
func New(env *api.Env, cfg Config) *Handler {
	cfg.Prefix = "/" + strings.Trim(cfg.Prefix, "/")
	return &Handler{env: env, cfg: cfg}
}

// Register mounts the protocol under its prefix. It must run behind the
// request middleware.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.Handle(h.cfg.Prefix+"/", h)
	mux.Handle(h.cfg.Prefix, h)
}

// call is one S3 request.
type call struct {
	h      *Handler
	w      http.ResponseWriter
	r      *http.Request
	req    *api.Request
	bucket string
	key    string
	q      url.Values
	cmd    *command

	principal core.Principal
	sig       *sigv4.Signature
	match     *sigv4.Match
	// signed holds the lowercase names of the signed headers.
	signed map[string]bool
}

// service returns the storage services acting as the caller.
func (c *call) service() *storage.Service { return c.req.ServiceAs(c.principal, c.cmd.op) }

// owner is the caller's user ID.
func (c *call) owner() string { return c.principal.Sub }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c := &call{h: h, w: w, r: r, req: api.FromContext(r.Context()), q: r.URL.Query()}
	if err := h.serve(c); err != nil {
		h.writeError(w, r, err)
	}
}

func (h *Handler) serve(c *call) error {
	if !c.req.Tenant.Features.S3Protocol {
		return &core.Error{Code: core.CodeFeatureNotEnabled, Status: http.StatusForbidden, Message: "feature not enabled for this tenant"}
	}
	rest := strings.TrimPrefix(strings.TrimPrefix(c.r.URL.Path, h.cfg.Prefix), "/")
	c.bucket, c.key, _ = strings.Cut(rest, "/")

	form := strings.HasPrefix(strings.ToLower(c.r.Header.Get("Content-Type")), "multipart/form-data")
	auth := c.r.Header.Get("Authorization")
	formAuth := !sigv4.IsAuthorizationHeader(auth) && !sigv4.IsPresignedQuery(c.q) && form
	if !formAuth {
		if err := h.authenticate(c); err != nil {
			return err
		}
	}
	if err := c.checkJSON(); err != nil {
		return err
	}
	if h.cfg.Iceberg != nil && strings.HasSuffix(c.bucket, storage.IcebergBucketSuffix) {
		if done, err := h.serveIceberg(c, form); done || err != nil {
			return err
		}
	}
	if err := h.route(c, form); err != nil {
		return err
	}
	if c.cmd == nil {
		c.w.WriteHeader(http.StatusNotFound)
		return nil
	}
	if formAuth && !c.cmd.form {
		return core.InvalidRequest("Multipart form data not supported")
	}
	return c.cmd.run(c)
}

// malformedXML reports a body that is not an XML document as upstream's
// parser does, and one with an unexpected shape as not matching the schema.
func malformedXML(err error) error {
	if errors.Is(err, s3xml.ErrMalformedXML) {
		detail := strings.TrimPrefix(err.Error(), s3xml.ErrMalformedXML.Error()+": ")
		return core.MalformedXML("Invalid XML payload: " + detail).Wrap(err)
	}
	return core.MalformedXML("The XML you provided was not well-formed or did not validate against our published schema").Wrap(err)
}

// maxJSONBody bounds a JSON request body, as Fastify's default body limit.
const maxJSONBody = 1 << 20

// checkJSON rejects a POST whose Content-Type is application/json but whose
// body is empty or not JSON, before any command runs. Only CreateMultipartUpload
// (?uploads) may send an empty JSON body.
func (c *call) checkJSON() error {
	if c.r.Method != http.MethodPost {
		return nil
	}
	mt, _, _ := mime.ParseMediaType(c.r.Header.Get("Content-Type"))
	if mt != "application/json" {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(c.r.Body, maxJSONBody+1))
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if len(data) > maxJSONBody {
		return core.EntityTooLarge("body", "1MB")
	}
	c.r.Body = io.NopCloser(bytes.NewReader(data))
	switch {
	case len(data) == 0 && c.q.Has("uploads"):
		return nil
	case len(data) == 0:
		return core.InvalidRequest("Body cannot be empty when content-type is set to 'application/json'")
	case !json.Valid(data):
		return core.InvalidRequest("Body is not valid JSON but content-type is set to 'application/json'")
	}
	return nil
}

// command is one S3 operation.
type command struct {
	op core.Operation
	// query are the query keys that select the command.
	query []string
	// form accepts a multipart form body.
	form bool
	run  func(*call) error
}

// Selector query keys, by path kind.
var (
	bucketSelectors = []string{"lifecycle", "versioning", "uploads", "location", "list-type", "delete"}
	objectSelectors = []string{"partNumber", "uploadId", "uploads", "attributes", "tagging"}
)

// Subresources that write requests may not use.
var (
	objectUnsupported = []string{
		"acl", "annotation", "encryption", "legal-hold", "part", "renameObject", "restore",
		"retention", "select", "tagging", "torrent",
	}
	bucketUnsupported = []string{
		"abac", "accelerate", "acl", "analytics", "cors", "default-storage-class", "encryption",
		"intelligent-tiering", "inventory", "logging", "metadataAnnotationTable", "metadataConfiguration",
		"metadataInventoryTable", "metadataJournalTable", "metadataTable", "metrics", "notification",
		"object-lock", "ownershipControls", "policy", "policyStatus", "publicAccessBlock", "replication",
		"requestPayment", "session", "tagging", "versions", "website",
	}
)

// route picks the command of a request, or none for a 404.
func (h *Handler) route(c *call, form bool) error {
	method := c.r.Method
	write := method != http.MethodGet && method != http.MethodHead
	has := c.q.Has
	if c.bucket == "" {
		if method == http.MethodGet {
			c.cmd = &command{op: core.OpS3ListBuckets, run: h.listBuckets}
		}
		return nil
	}
	selectors, unsupported := bucketSelectors, bucketUnsupported
	if c.key != "" {
		selectors, unsupported = objectSelectors, objectUnsupported
		if method == http.MethodPut && c.r.Header.Get("X-Amz-Copy-Source") != "" && c.signed != nil && !c.signed["x-amz-copy-source"] {
			return core.AccessDenied(`The "x-amz-copy-source" header must be included in the request's SignedHeaders`)
		}
	}
	if write {
		for _, k := range unsupported {
			if has(k) {
				return core.NotImplemented(k)
			}
		}
	}
	cmd := func(op core.Operation, run func(*call) error, query ...string) *command {
		return &command{op: op, query: query, run: run}
	}
	if c.key == "" {
		switch method {
		case http.MethodGet:
			switch {
			case has("lifecycle"):
				c.cmd = cmd(core.OpS3GetLifecycle, h.getLifecycle, "lifecycle")
			case has("versioning"):
				c.cmd = cmd(core.OpS3GetVersioning, h.getVersioning, "versioning")
			case has("uploads"):
				c.cmd = cmd(core.OpS3ListMultipart, h.listMultipartUploads, "uploads")
			case has("location"):
				c.cmd = cmd(core.OpS3GetLocation, h.getLocation, "location")
			case c.q.Get("list-type") == "2":
				c.cmd = cmd(core.OpS3ListObjects, h.listObjectsV2, "list-type")
			default:
				c.cmd = cmd(core.OpS3ListObjects, h.listObjectsV1)
			}
		case http.MethodPut:
			switch {
			case has("lifecycle"):
				c.cmd = cmd(core.OpS3PutLifecycle, h.putLifecycle, "lifecycle")
			case has("versioning"):
				c.cmd = cmd(core.OpS3PutVersioning, h.putVersioning, "versioning")
			default:
				c.cmd = cmd(core.OpS3CreateBucket, h.createBucket)
			}
		case http.MethodDelete:
			if has("lifecycle") {
				c.cmd = cmd(core.OpS3DeleteLifecycle, h.deleteLifecycle, "lifecycle")
			} else {
				c.cmd = cmd(core.OpS3DeleteBucket, h.deleteBucket)
			}
		case http.MethodPost:
			switch {
			case has("delete"):
				c.cmd = cmd(core.OpS3DeleteObjects, h.deleteObjects, "delete")
			case form:
				c.cmd = cmd(core.OpS3Upload, h.postObject)
				c.cmd.form = true
			}
		case http.MethodHead:
			c.cmd = cmd(core.OpS3HeadBucket, h.headBucket)
		}
	} else {
		copySource := c.r.Header.Get("X-Amz-Copy-Source") != ""
		switch method {
		case http.MethodPut:
			switch {
			case has("partNumber") && has("uploadId") && copySource:
				c.cmd = cmd(core.OpS3UploadPartCopy, h.uploadPartCopy, "partNumber", "uploadId")
			case copySource:
				c.cmd = cmd(core.OpS3CopyObject, h.copyObject)
			case has("uploadId") && has("partNumber"):
				c.cmd = cmd(core.OpS3UploadPart, h.uploadPart, "partNumber", "uploadId")
			default:
				c.cmd = cmd(core.OpS3Upload, h.putObject)
			}
		case http.MethodHead:
			c.cmd = cmd(core.OpS3HeadObject, h.headObject)
		case http.MethodPost:
			switch {
			case has("uploadId"):
				c.cmd = cmd(core.OpS3CompleteMultipart, h.completeMultipart, "uploadId")
			case has("uploads"):
				c.cmd = cmd(core.OpS3CreateMultipart, h.createMultipart, "uploads")
			}
		case http.MethodDelete:
			if has("uploadId") {
				c.cmd = cmd(core.OpS3AbortMultipart, h.abortMultipart, "uploadId")
			} else {
				c.cmd = cmd(core.OpS3DeleteObject, h.deleteObject)
			}
		case http.MethodGet:
			switch {
			case has("uploadId"):
				c.cmd = cmd(core.OpS3ListParts, h.listParts, "uploadId")
			case has("attributes"):
				c.cmd = cmd(core.OpS3GetAttributes, h.getObjectAttributes, "attributes")
			case has("tagging"):
				c.cmd = cmd(core.OpS3GetTagging, h.getObjectTagging, "tagging")
			default:
				c.cmd = cmd(core.OpS3GetObject, h.getObject)
			}
		}
	}
	if c.cmd != nil && write {
		for _, k := range selectors {
			if has(k) && !slices.Contains(c.cmd.query, k) {
				return core.MethodNotAllowed(k)
			}
		}
	}
	return nil
}

// writeXML writes an XML document.
func writeXML(w http.ResponseWriter, status int, v any) error {
	body, err := s3xml.Marshal(v)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", s3xml.ContentType)
	w.WriteHeader(status)
	_, _ = w.Write(body)
	return nil
}

// writeError writes err as an S3 error document.
func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	if se, ok := errors.AsType[*sigv4.Error](err); ok {
		err = api.FromSigV4(se)
	}
	ce := api.AsCoreError(err)
	id := ""
	if req := api.FromContext(r.Context()); req != nil {
		id = req.ID
	}
	if ce.Status >= http.StatusInternalServerError {
		h.env.Logger.ErrorContext(r.Context(), "s3 request failed", "request_id", id, "method", r.Method, "path", r.URL.Path, "error", err)
	}
	doc := s3xml.Error{
		Resource: s3xml.ErrorResource(r.RequestURI, h.cfg.Prefix),
		Code:     string(ce.Code),
		Message:  ce.Message,
	}
	if ce.Code == core.CodeRequestTimeTooSkewed {
		doc.ServerTime = s3xml.TimePtr(h.env.Clock())
	}
	w.Header().Del("Content-Length")
	w.Header().Del("ETag")
	if r.Method == http.MethodHead {
		w.WriteHeader(ce.Status)
		return
	}
	_ = writeXML(w, ce.Status, doc)
}
