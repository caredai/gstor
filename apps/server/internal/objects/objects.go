package objects

import (
	"errors"
	"io"
	"net/http"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/caredai/gstor/apps/server/internal/api"
	"github.com/caredai/gstor/apps/server/internal/rpc"
	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/delivery"
	"github.com/caredai/gstor/libs/storage"
	"github.com/caredai/gstor/libs/token"
)

// Handler serves the object data plane.
type Handler struct {
	env   *api.Env
	cache delivery.CachePolicy
}

// New returns the data plane handlers. Requests must pass through
// env.Middleware first.
func New(env *api.Env, cache delivery.CachePolicy) *Handler {
	return &Handler{env: env, cache: cache}
}

// Register adds the data plane routes to mux.
func (h *Handler) Register(mux *http.ServeMux) {
	const key = "{bucket}/{key...}"
	mux.HandleFunc("POST "+api.ObjectsPath+key, h.upload)
	mux.HandleFunc("PUT "+api.ObjectsPath+key, h.upload)
	mux.HandleFunc("GET "+api.ObjectsPath+key, h.getAuthenticated)
	mux.HandleFunc("HEAD "+api.ObjectsPath+key, h.getAuthenticated)
	mux.HandleFunc("GET "+api.PublicPath+key, h.getPublic)
	mux.HandleFunc("HEAD "+api.PublicPath+key, h.getPublic)
	mux.HandleFunc("GET "+api.SignedPath+key, h.getSigned)
	mux.HandleFunc("HEAD "+api.SignedPath+key, h.getSigned)
	mux.HandleFunc("PUT "+api.SignedUploadPath+key, h.uploadSigned)
	mux.HandleFunc("POST "+api.SignedUploadPath+key, h.uploadSigned)
}

func request(r *http.Request) (*api.Request, error) {
	req := api.FromContext(r.Context())
	if req == nil {
		return nil, errors.New("objects: no request state; api.Middleware is not installed")
	}
	return req, nil
}

// upload creates an object (POST) or creates or replaces one (PUT).
func (h *Handler) upload(w http.ResponseWriter, r *http.Request) {
	req, err := request(r)
	if err != nil {
		h.env.WriteError(w, r, err)
		return
	}
	op, up := core.OpObjectUpload, upsert(r.Header)
	if r.Method == http.MethodPut {
		op, up = core.OpObjectUploadUpdate, true
	}
	p, err := req.Principal()
	if err != nil {
		h.env.WriteError(w, r, err)
		return
	}
	h.store(w, r, req.ServiceAs(p, op), p.Sub, up)
}

// uploadSigned uploads with a signed upload token, as its owner.
func (h *Handler) uploadSigned(w http.ResponseWriter, r *http.Request) {
	req, err := request(r)
	if err != nil {
		h.env.WriteError(w, r, err)
		return
	}
	s := req.Super(core.OpObjectUploadSigned)
	claims, _, err := s.VerifySignedURL(r.URL.Query().Get("token"), token.ScopeUpload, r.PathValue("bucket"), r.PathValue("key"))
	if err != nil {
		h.env.WriteError(w, r, err)
		return
	}
	h.store(w, r, s, claims.Owner, claims.Upsert)
}

func (h *Handler) store(w http.ResponseWriter, r *http.Request, s *storage.Service, owner string, upsert bool) {
	u := storage.UploadRequest{
		BucketID: r.PathValue("bucket"), Name: r.PathValue("key"), OwnerID: owner,
		Upsert: upsert, UploadType: core.UploadStandard,
	}
	if err := parseUpload(r, &u); err != nil {
		h.env.WriteError(w, r, err)
		return
	}
	out, err := s.Upload(r.Context(), u)
	if err != nil {
		h.env.WriteError(w, r, err)
		return
	}
	writeObject(w, http.StatusOK, out.Object)
}

var jsonOptions = protojson.MarshalOptions{UseProtoNames: true}

// writeObject writes the uploaded object as the JSON of its Object message.
func writeObject(w http.ResponseWriter, status int, o core.Object) {
	b, err := jsonOptions.Marshal(rpc.ObjectProto(o))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// getAuthenticated downloads an object the caller can read.
func (h *Handler) getAuthenticated(w http.ResponseWriter, r *http.Request) {
	req, err := request(r)
	if err != nil {
		h.env.WriteError(w, r, err)
		return
	}
	op := core.OpObjectGetAuthenticated
	if r.Method == http.MethodHead {
		op = core.OpObjectInfoAuth
	}
	s, err := req.Service(op)
	if err != nil {
		h.env.WriteError(w, r, err)
		return
	}
	o, err := s.FindObject(r.Context(), r.PathValue("bucket"), r.PathValue("key"), r.URL.Query().Get("version"))
	if err != nil {
		h.env.WriteError(w, r, err)
		return
	}
	h.render(w, r, req, s, o, delivery.Delivery{})
}

// getPublic downloads an object of a public bucket.
func (h *Handler) getPublic(w http.ResponseWriter, r *http.Request) {
	req, err := request(r)
	if err != nil {
		h.env.WriteError(w, r, err)
		return
	}
	op := core.OpObjectGetPublic
	if r.Method == http.MethodHead {
		op = core.OpObjectInfoPublic
	}
	s := req.Anon(op)
	o, err := s.FindPublicObject(r.Context(), r.PathValue("bucket"), r.PathValue("key"), r.URL.Query().Get("version"))
	if err != nil {
		h.env.WriteError(w, r, err)
		return
	}
	h.render(w, r, req, s, o, delivery.Delivery{})
}

// getSigned downloads the object a signed URL token names.
func (h *Handler) getSigned(w http.ResponseWriter, r *http.Request) {
	req, err := request(r)
	if err != nil {
		h.env.WriteError(w, r, err)
		return
	}
	s := req.Super(core.OpObjectGetSigned)
	bucket, key := r.PathValue("bucket"), r.PathValue("key")
	claims, exp, err := s.VerifySignedURL(r.URL.Query().Get("token"), token.ScopeDownload, bucket, key)
	if err != nil {
		h.env.WriteError(w, r, err)
		return
	}
	o, err := s.FindObject(r.Context(), bucket, key, claims.VersionID)
	if err != nil {
		h.env.WriteError(w, r, err)
		return
	}
	h.render(w, r, req, s, o, delivery.Delivery{Expires: exp.UTC().Format(http.TimeFormat)})
}

// render writes an object version: its headers from the row for HEAD, or
// its bytes from the backend for GET, honoring Range and the conditional
// headers.
func (h *Handler) render(w http.ResponseWriter, r *http.Request, req *api.Request, s *storage.Service, o core.Object, d delivery.Delivery) {
	q := r.URL.Query()
	if q.Has("download") {
		name := q.Get("download")
		d.Download = &name
	}
	md := core.ObjectMetadata{}
	if o.Metadata != nil {
		md = *o.Metadata
	}
	d.XRobotsTag = md.XRobotsTag
	pre := delivery.PreconditionsFrom(r.Header, req.Now())
	if r.Method == http.MethodHead {
		d.Head = true
		lastModified := o.UpdatedAt
		if md.LastModified != nil {
			lastModified = *md.LastModified
		}
		switch pre.EvaluateRead(md.ETag, lastModified) {
		case delivery.NotModified:
			delivery.WriteNotModified(w.Header())
			w.WriteHeader(http.StatusNotModified)
			return
		case delivery.PreconditionFailed:
			h.env.WriteError(w, r, core.PreconditionFailed())
			return
		}
		status := h.cache.WriteHeaders(w.Header(), r.Header, asset(md, lastModified, md.Size, ""), d)
		w.WriteHeader(status)
		return
	}
	opts := core.GetOptions{Preconditions: pre}
	if v := r.Header.Get("Range"); v != "" {
		br, err := delivery.ParseRange(v, md.Size)
		if err != nil {
			h.env.WriteError(w, r, core.InvalidRange().Wrap(err))
			return
		}
		opts.Range = &br
	}
	obj, err := s.Open(r.Context(), o, opts)
	if err != nil {
		if ce := core.AsError(err); ce != nil && ce.Code == core.CodeNoSuchKey {
			w.Header().Set("Cache-Control", "no-store")
		}
		h.env.WriteError(w, r, err)
		return
	}
	if obj.Body != nil {
		defer func() { _ = obj.Body.Close() }()
	}
	if obj.Status == http.StatusNotModified {
		delivery.WriteNotModified(w.Header())
		w.WriteHeader(http.StatusNotModified)
		return
	}
	lastModified := o.UpdatedAt
	if obj.Metadata.LastModified != nil {
		lastModified = *obj.Metadata.LastModified
	}
	a := asset(obj.Metadata, lastModified, obj.Metadata.ContentLength, obj.ContentRange)
	a.Status = obj.Status
	if a.ContentType == "" {
		a.ContentType = md.Mimetype
	}
	if a.CacheControl == "" {
		a.CacheControl = md.CacheControl
	}
	status := h.cache.WriteHeaders(w.Header(), r.Header, a, d)
	w.WriteHeader(status)
	if _, err := io.Copy(w, obj.Body); err != nil && r.Context().Err() == nil {
		h.env.Logger.WarnContext(r.Context(), "download interrupted", "request_id", req.ID, "error", err)
	}
}

func asset(md core.ObjectMetadata, lastModified time.Time, length int64, contentRange string) delivery.Asset {
	return delivery.Asset{
		ContentType: md.Mimetype, ETag: md.ETag, CacheControl: md.CacheControl,
		ContentEncoding: md.ContentEncoding, LastModified: lastModified,
		ContentLength: length, ContentRange: contentRange,
	}
}
