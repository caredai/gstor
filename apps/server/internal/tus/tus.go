package tus

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/caredai/gstor/apps/server/internal/api"
	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/storage"
	"github.com/caredai/gstor/libs/token"
	"github.com/caredai/gstor/libs/tusproto"
)

// Config holds the TUS settings.
type Config struct {
	// Path is the base path of uploads, such as "/upload/resumable".
	Path string
	// PublicURL, when set, is the base of upload URLs; otherwise they are
	// built from the request.
	PublicURL string
	// Expiry is how long an upload may stay incomplete.
	Expiry time.Duration
}

// Handler serves the TUS protocol.
type Handler struct {
	env *api.Env
	cfg Config
}

// New returns the TUS handler.
func New(env *api.Env, cfg Config) *Handler {
	cfg.Path = "/" + strings.Trim(cfg.Path, "/")
	cfg.PublicURL = strings.TrimSuffix(cfg.PublicURL, "/")
	return &Handler{env: env, cfg: cfg}
}

// Register mounts the protocol under its path. It must run behind the
// request middleware.
func (h *Handler) Register(mux *http.ServeMux) {
	for _, base := range []string{h.cfg.Path, h.cfg.Path + tusproto.SignedSuffix} {
		mux.Handle(base, h)
		mux.Handle(base+"/", h)
	}
}

// call is one TUS request.
type call struct {
	w    http.ResponseWriter
	r    *http.Request
	req  *api.Request
	base string
	// signed marks a request authorized by a signed upload token.
	signed bool
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hd := w.Header()
	hd.Set(tusproto.HeaderResumable, tusproto.Version)
	hd.Set("Access-Control-Allow-Origin", "*")
	hd.Set("Access-Control-Expose-Headers", strings.Join(tusproto.ExposedHeaders, ", "))
	c := &call{w: w, r: r, req: api.FromContext(r.Context())}
	if err := h.serve(c); err != nil {
		h.writeError(c, err)
	}
}

func (h *Handler) serve(c *call) error {
	method := c.r.Method
	if o := c.r.Header.Get(tusproto.HeaderMethodOverride); o != "" && method == http.MethodPost {
		method = strings.ToUpper(o)
	}
	path := strings.TrimSuffix(c.r.URL.Path, "/")
	c.base = h.cfg.Path
	if path == h.cfg.Path+tusproto.SignedSuffix || strings.HasPrefix(path, h.cfg.Path+tusproto.SignedSuffix+"/") {
		c.base, c.signed = h.cfg.Path+tusproto.SignedSuffix, true
	}
	segment := ""
	if path != c.base {
		segment = strings.TrimPrefix(path, c.base+"/")
		if strings.Contains(segment, "/") {
			return tusproto.ErrNotFound
		}
	}
	if method == http.MethodOptions {
		return h.options(c)
	}
	if c.r.Header.Get(tusproto.HeaderResumable) != tusproto.Version {
		return tusproto.ErrUnsupported
	}
	if segment == "" {
		if method != http.MethodPost {
			return &tusproto.Error{Status: http.StatusMethodNotAllowed, Body: "Method not allowed\n"}
		}
		return h.create(c)
	}
	id, err := tusproto.ParseURLID(c.req.Tenant.ID, segment)
	if err != nil {
		return tusproto.ErrNotFound
	}
	switch method {
	case http.MethodHead:
		return h.head(c, id)
	case http.MethodPatch:
		return h.patch(c, id)
	case http.MethodDelete:
		return h.terminate(c, id)
	}
	return &tusproto.Error{Status: http.StatusMethodNotAllowed, Body: "Method not allowed\n"}
}

func (h *Handler) maxSize(c *call) int64 {
	if l := c.req.Tenant.Features.FileSizeLimit; l > 0 {
		return l
	}
	return core.DefaultFileSizeLimit
}

func (h *Handler) options(c *call) error {
	hd := c.w.Header()
	hd.Set(tusproto.HeaderVersion, tusproto.Version)
	hd.Set(tusproto.HeaderExtension, strings.Join(tusproto.Extensions, ","))
	hd.Set(tusproto.HeaderMaxSize, strconv.FormatInt(h.maxSize(c), 10))
	hd.Set("Access-Control-Allow-Methods", strings.Join(tusproto.Methods, ", "))
	hd.Set("Access-Control-Allow-Headers", strings.Join(tusproto.AllowedHeaders, ", "))
	hd.Set("Access-Control-Max-Age", strconv.Itoa(tusproto.MaxAge))
	c.w.WriteHeader(http.StatusNoContent)
	return nil
}

// caller resolves who acts: the bearer of the request's JWT, or the owner
// a signed upload token names for bucket and key.
func (h *Handler) caller(c *call, op core.Operation, bucket, key string) (*storage.Service, string, bool, error) {
	if c.signed {
		s := c.req.Super(op)
		claims, _, err := s.VerifySignedURL(c.r.Header.Get(tusproto.HeaderSignature), token.ScopeUpload, bucket, key)
		if err != nil {
			return nil, "", false, err
		}
		return s, claims.Owner, claims.Upsert, nil
	}
	p, err := c.req.Principal()
	if err != nil {
		return nil, "", false, err
	}
	return c.req.ServiceAs(p, op), p.Sub, strings.EqualFold(c.r.Header.Get(tusproto.HeaderUpsert), "true"), nil
}

func (h *Handler) create(c *call) error {
	if c.r.Header.Get(tusproto.HeaderUploadConcat) != "" {
		return tusproto.ErrConcatenation
	}
	if c.r.Header.Get(tusproto.HeaderUploadDeferLength) != "" {
		return tusproto.ErrDeferLength
	}
	length, ok := tusproto.ParseSize(c.r.Header.Get(tusproto.HeaderUploadLength))
	if !ok {
		return tusproto.ErrInvalidLength
	}
	if length > h.maxSize(c) {
		return tusproto.ErrMaxSizeExceeded
	}
	raw := c.r.Header.Get(tusproto.HeaderUploadMetadata)
	meta, err := tusproto.ParseMetadata(raw)
	if err != nil {
		return err
	}
	bucket, key := meta[tusproto.MetaBucketName], meta[tusproto.MetaObjectName]
	if bucket == "" {
		return core.InvalidParameter("bucketName", "Upload-Metadata must include bucketName")
	}
	if key == "" {
		return core.InvalidParameter("objectName", "Upload-Metadata must include objectName")
	}
	s, owner, upsert, err := h.caller(c, core.OpTusCreate, bucket, key)
	if err != nil {
		return err
	}
	cacheControl := ""
	if v, ok := meta[tusproto.MetaCacheControl]; ok {
		cacheControl = tusproto.CacheControl(v)
	}
	ctx := c.r.Context()
	u, err := s.CreateResumable(ctx, storage.ResumableRequest{
		BucketID: bucket, Name: key, OwnerID: owner, Length: length, Upsert: upsert,
		ContentType: meta[tusproto.MetaContentType], CacheControl: cacheControl,
		ContentEncoding: meta[tusproto.MetaContentEncoding], UserMetadata: meta.UserMetadata(), Metadata: raw,
	})
	if err != nil {
		return err
	}
	id := tusproto.UploadID{Tenant: c.req.Tenant.ID, Bucket: bucket, Key: key, Version: u.Version}
	hd := c.w.Header()
	hd.Set("Location", h.uploadURL(c, id))
	if c.r.Header.Get("Content-Type") == tusproto.ContentTypeOffset && !u.Done() {
		// creation-with-upload.
		if err := checkLength(c.r, u); err != nil {
			return err
		}
		u, err = s.WriteResumable(ctx, bucket, key, u.Version, owner, 0, c.r.Body)
		if err != nil {
			return h.writeFailed(c, err)
		}
		hd.Set(tusproto.HeaderUploadOffset, strconv.FormatInt(u.Offset, 10))
	}
	if u.Object == nil {
		hd.Set(tusproto.HeaderUploadExpires, tusproto.FormatExpires(u.CreatedAt.Add(h.cfg.Expiry)))
	}
	setObject(hd, u)
	c.w.WriteHeader(http.StatusCreated)
	return nil
}

// uploadURL returns the URL of an upload.
func (h *Handler) uploadURL(c *call, id tusproto.UploadID) string {
	base := h.cfg.PublicURL
	if base == "" {
		proto := "http"
		if c.r.TLS != nil {
			proto = "https"
		}
		if p := c.r.Header.Get("X-Forwarded-Proto"); p == "http" || p == "https" {
			proto = p
		}
		host := c.r.Host
		if fh := c.r.Header.Get("X-Forwarded-Host"); fh != "" {
			host = fh
		}
		base = proto + "://" + host
	}
	return base + c.base + "/" + id.URLID()
}

// checkLength refuses a body that declares more bytes than the upload has
// left.
func checkLength(r *http.Request, u *storage.ResumableUpload) error {
	if r.ContentLength > 0 && u.Offset+r.ContentLength > u.Length {
		return tusproto.ErrSizeExceeded
	}
	return nil
}

func setObject(hd http.Header, u *storage.ResumableUpload) {
	if u.Object == nil {
		return
	}
	hd.Set(tusproto.HeaderObjectID, u.Object.ID)
	hd.Set(tusproto.HeaderObjectVersionID, u.Object.Version)
}

// load returns an upload the caller may write, expiring it when its time
// has passed.
func (h *Handler) load(c *call, op core.Operation, id tusproto.UploadID) (*storage.Service, string, *storage.ResumableUpload, error) {
	s, owner, _, err := h.caller(c, op, id.Bucket, id.Key)
	if err != nil {
		return nil, "", nil, err
	}
	ctx := c.r.Context()
	u, err := s.GetResumable(ctx, id.Bucket, id.Key, id.Version, owner)
	if err != nil {
		return nil, "", nil, err
	}
	if h.cfg.Expiry > 0 && !c.req.Now().Before(u.CreatedAt.Add(h.cfg.Expiry)) {
		if err := c.req.Super(op).ExpireResumable(ctx, id.Bucket, id.Key, id.Version); err != nil && !core.HasCode(err, core.CodeNoSuchUpload) {
			h.env.Logger.ErrorContext(ctx, "expire resumable upload", "request_id", c.req.ID, "error", err)
		}
		return nil, "", nil, tusproto.ErrGone
	}
	return s, owner, u, nil
}

func (h *Handler) head(c *call, id tusproto.UploadID) error {
	_, _, u, err := h.load(c, core.OpTusGet, id)
	if err != nil {
		return err
	}
	hd := c.w.Header()
	hd.Set("Cache-Control", "no-store")
	hd.Set(tusproto.HeaderUploadOffset, strconv.FormatInt(u.Offset, 10))
	hd.Set(tusproto.HeaderUploadLength, strconv.FormatInt(u.Length, 10))
	if u.Metadata != "" {
		hd.Set(tusproto.HeaderUploadMetadata, u.Metadata)
	}
	hd.Set(tusproto.HeaderUploadExpires, tusproto.FormatExpires(u.CreatedAt.Add(h.cfg.Expiry)))
	c.w.WriteHeader(http.StatusOK)
	return nil
}

func (h *Handler) patch(c *call, id tusproto.UploadID) error {
	if c.r.Header.Get("Content-Type") != tusproto.ContentTypeOffset {
		return tusproto.ErrInvalidMediaType
	}
	offset, ok := tusproto.ParseSize(c.r.Header.Get(tusproto.HeaderUploadOffset))
	if !ok {
		return tusproto.ErrMissingOffset
	}
	s, owner, u, err := h.load(c, core.OpTusPart, id)
	if err != nil {
		return err
	}
	if offset != u.Offset {
		return tusproto.ErrOffsetConflict
	}
	if err := checkLength(c.r, u); err != nil {
		return err
	}
	u, err = s.WriteResumable(c.r.Context(), id.Bucket, id.Key, id.Version, owner, offset, c.r.Body)
	if err != nil {
		return h.writeFailed(c, err)
	}
	hd := c.w.Header()
	hd.Set(tusproto.HeaderUploadOffset, strconv.FormatInt(u.Offset, 10))
	if u.Object == nil {
		hd.Set(tusproto.HeaderUploadExpires, tusproto.FormatExpires(u.CreatedAt.Add(h.cfg.Expiry)))
	}
	setObject(hd, u)
	c.w.WriteHeader(http.StatusNoContent)
	return nil
}

// writeFailed converts the error of a write.
func (h *Handler) writeFailed(c *call, err error) error {
	switch {
	case errors.Is(err, storage.ErrResumableOffset):
		return tusproto.ErrOffsetConflict
	case errors.Is(err, storage.ErrResumableSize):
		return tusproto.ErrSizeExceeded
	}
	if _, ok := errors.AsType[*core.Error](err); ok {
		return err
	}
	if c.r.Context().Err() != nil {
		return err
	}
	h.env.Logger.ErrorContext(c.r.Context(), "resumable upload write failed", "request_id", c.req.ID, "error", err)
	return tusproto.ErrWrite
}

func (h *Handler) terminate(c *call, id tusproto.UploadID) error {
	s, owner, _, err := h.caller(c, core.OpTusDelete, id.Bucket, id.Key)
	if err != nil {
		return err
	}
	if err := s.DeleteResumable(c.r.Context(), id.Bucket, id.Key, id.Version, owner); err != nil {
		return err
	}
	c.w.WriteHeader(http.StatusNoContent)
	return nil
}

// writeError answers with a plain-text error, as TUS clients expect.
func (h *Handler) writeError(c *call, err error) {
	var status int
	var body string
	if te, ok := errors.AsType[*tusproto.Error](err); ok {
		status, body = te.Status, te.Body
	} else {
		if core.HasCode(err, core.CodeNoSuchUpload) {
			status, body = tusproto.ErrNotFound.Status, tusproto.ErrNotFound.Body
		} else {
			ce := api.AsCoreError(err)
			status, body = ce.Status, ce.Message
			if status >= http.StatusInternalServerError {
				id := ""
				if c.req != nil {
					id = c.req.ID
				}
				h.env.Logger.ErrorContext(c.r.Context(), "tus request failed", "request_id", id, "method", c.r.Method, "path", c.r.URL.Path, "error", err)
			}
		}
	}
	hd := c.w.Header()
	hd.Del(tusproto.HeaderUploadOffset)
	hd.Del("Location")
	hd.Set("Content-Type", "text/plain; charset=utf-8")
	c.w.WriteHeader(status)
	if c.r.Method != http.MethodHead {
		_, _ = c.w.Write([]byte(body))
	}
}
