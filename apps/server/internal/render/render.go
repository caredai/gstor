package render

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/caredai/gstor/apps/server/internal/api"
	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/delivery"
	"github.com/caredai/gstor/libs/storage"
	"github.com/caredai/gstor/libs/token"
	"github.com/caredai/gstor/libs/transform"
)

// Route prefixes under api.RenderPath.
const (
	AuthenticatedPath = api.RenderPath + "authenticated/"
	PublicPath        = api.RenderPath + "public/"
	SignedPath        = api.RenderSignedPath
)

// sourceTTL is how long imgproxy may read the source through its URL.
const sourceTTL = 10 * time.Minute

// Retries of an imgproxy request that failed transiently.
const (
	maxRetries   = 5
	retryBackoff = 50 * time.Millisecond
	maxBackoff   = time.Second
)

// Config configures the render routes.
type Config struct {
	// ImgproxyURL is the base URL of imgproxy.
	ImgproxyURL string
	// Timeout bounds each imgproxy request; 0 means 15 seconds.
	Timeout time.Duration
	// ETagBuster is mixed into representation entity-tags, so that changing
	// it invalidates every cached render.
	ETagBuster string
	// Limits clamp the output size.
	Limits transform.Limits
	// Cache holds the download caching settings.
	Cache delivery.CachePolicy
	// RatePerSecond limits renders per tenant, client and path; 0 disables
	// the limit. Burst is the bucket size; 0 means one second's worth.
	RatePerSecond float64
	Burst         int
	// Client sends the imgproxy requests; nil uses a default client.
	Client *http.Client
}

// Handler serves the render routes.
type Handler struct {
	env     *api.Env
	cfg     Config
	client  *http.Client
	limiter *limiter
}

// New returns the render handlers. Requests must pass through
// env.Middleware first.
func New(env *api.Env, cfg Config) *Handler {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 15 * time.Second
	}
	if cfg.Limits == (transform.Limits{}) {
		cfg.Limits = transform.DefaultLimits
	}
	cfg.ImgproxyURL = strings.TrimSuffix(cfg.ImgproxyURL, "/")
	client := cfg.Client
	if client == nil {
		client = &http.Client{}
	}
	return &Handler{env: env, cfg: cfg, client: client, limiter: newLimiter(cfg.RatePerSecond, cfg.Burst)}
}

// Register adds the render routes to mux.
func (h *Handler) Register(mux *http.ServeMux) {
	const key = "{bucket}/{key...}"
	mux.HandleFunc("GET "+AuthenticatedPath+key, h.authenticated)
	mux.HandleFunc("GET "+PublicPath+key, h.public)
	mux.HandleFunc("GET "+SignedPath+key, h.signed)
}

// source is an authorized object and how to render it.
type source struct {
	s       *storage.Service
	o       core.Object
	opts    transform.Options
	deliver delivery.Delivery
}

func (h *Handler) authenticated(w http.ResponseWriter, r *http.Request) {
	h.serve(w, r, func(req *api.Request) (source, error) {
		opts, err := queryOptions(r)
		if err != nil {
			return source{}, err
		}
		s, err := req.Service(core.OpRenderAuthenticated)
		if err != nil {
			return source{}, err
		}
		o, err := s.FindObject(r.Context(), r.PathValue("bucket"), r.PathValue("key"), r.URL.Query().Get("version"))
		return source{s: s, o: o, opts: opts}, err
	})
}

func (h *Handler) public(w http.ResponseWriter, r *http.Request) {
	h.serve(w, r, func(req *api.Request) (source, error) {
		opts, err := queryOptions(r)
		if err != nil {
			return source{}, err
		}
		s := req.Anon(core.OpRenderPublic)
		o, err := s.FindPublicObject(r.Context(), r.PathValue("bucket"), r.PathValue("key"), r.URL.Query().Get("version"))
		return source{s: s, o: o, opts: opts}, err
	})
}

// signed renders with the transformations of a signed URL token; the
// query's transformations are ignored.
func (h *Handler) signed(w http.ResponseWriter, r *http.Request) {
	h.serve(w, r, func(req *api.Request) (source, error) {
		s := req.Super(core.OpRenderSigned)
		bucket, key := r.PathValue("bucket"), r.PathValue("key")
		claims, exp, err := s.VerifySignedURL(r.URL.Query().Get("token"), token.ScopeDownload, bucket, key)
		if err != nil {
			return source{}, err
		}
		opts := transform.Parse(claims.Transformations)
		if err := opts.Validate(); err != nil {
			return source{}, invalidOptions(err)
		}
		o, err := s.FindObject(r.Context(), bucket, key, claims.VersionID)
		return source{s: s, o: o, opts: opts, deliver: delivery.Delivery{Expires: exp.UTC().Format(http.TimeFormat)}}, err
	})
}

func (h *Handler) serve(w http.ResponseWriter, r *http.Request, find func(*api.Request) (source, error)) {
	req := api.FromContext(r.Context())
	if req == nil {
		h.env.WriteError(w, r, errors.New("render: no request state; api.Middleware is not installed"))
		return
	}
	if err := h.admit(req, r); err != nil {
		h.env.WriteError(w, r, err)
		return
	}
	src, err := find(req)
	if err != nil {
		if ce := core.AsError(err); ce != nil && ce.Code == core.CodeNoSuchKey {
			w.Header().Set("Cache-Control", "no-store")
		}
		h.env.WriteError(w, r, err)
		return
	}
	if err := h.render(w, r, req, src); err != nil {
		h.env.WriteError(w, r, err)
	}
}

// admit checks the tenant's feature and the rate limit.
func (h *Handler) admit(req *api.Request, r *http.Request) error {
	if !req.Tenant.Features.ImageTransformation {
		return &core.Error{Code: core.CodeFeatureNotEnabled, Status: http.StatusForbidden, Message: "feature not enabled for this tenant"}
	}
	if h.limiter == nil {
		return nil
	}
	ok, wait := h.limiter.allow(req.Tenant.ID+"-"+clientIP(r)+"-"+r.URL.Path, req.Now())
	if !ok {
		seconds := int(math.Ceil(wait.Seconds()))
		unit := "seconds"
		if seconds == 1 {
			unit = "second"
		}
		return core.SlowDown(fmt.Sprintf("Rate limit exceeded, retry in %d %s", seconds, unit))
	}
	return nil
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, req *api.Request, src source) error {
	md := core.ObjectMetadata{}
	if src.o.Metadata != nil {
		md = *src.o.Metadata
	}
	if md.ContentEncoding != "" {
		return core.InvalidRequest("Cannot transform a content-encoded object")
	}
	segments, err := src.opts.Segments(h.cfg.Limits, false)
	if err != nil {
		return invalidOptions(err)
	}
	limits := transform.LimitSegments(req.Tenant.Features.MaxResolution)
	follows := src.opts.FollowsAccept()
	accept := ""
	if follows {
		accept = transform.SanitizeAccept(r.Header.Get("Accept"))
	}
	etag := transform.RepresentationETag(md.ETag, []string{
		strings.Join(segments, ","), strings.Join(limits, ","),
		transform.AcceptFormats(accept, follows), h.cfg.ETagBuster,
	})
	vary := ""
	if follows {
		vary = "Accept"
	}
	lastModified := src.o.UpdatedAt
	if md.LastModified != nil {
		lastModified = *md.LastModified
	}
	switch delivery.PreconditionsFrom(r.Header, req.Now()).EvaluateRead(etag, lastModified) {
	case delivery.NotModified:
		if vary != "" {
			w.Header().Set("Vary", vary)
		}
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		if len(segments) > 0 {
			w.Header().Set("X-Transformations", strings.Join(segments, ","))
		}
		w.WriteHeader(http.StatusNotModified)
		return nil
	case delivery.PreconditionFailed:
		return core.PreconditionFailed()
	}

	sourceURL, err := src.s.SourceURL(r.Context(), src.o, sourceTTL)
	if err != nil {
		return err
	}
	resp, err := h.fetch(r.Context(), h.cfg.ImgproxyURL+transform.Path(segments, limits, sourceURL), accept)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	d := src.deliver
	if q := r.URL.Query(); q.Has("download") {
		name := q.Get("download")
		d.Download = &name
	}
	d.XRobotsTag = md.XRobotsTag
	a := delivery.Asset{
		ContentType: resp.Header.Get("Content-Type"), ETag: etag,
		CacheControl: md.CacheControl, Vary: vary, ContentLength: resp.ContentLength,
		Transformations: segments,
	}
	if a.CacheControl == "" {
		a.CacheControl = "no-cache"
	}
	if t, err := http.ParseTime(resp.Header.Get("Last-Modified")); err == nil {
		a.LastModified = t
	}
	status := h.cfg.Cache.WriteHeaders(w.Header(), r.Header, a, d)
	w.WriteHeader(status)
	if _, err := io.Copy(w, resp.Body); err != nil {
		if r.Context().Err() == nil {
			h.env.Logger.WarnContext(r.Context(), "render interrupted", "request_id", req.ID, "error", err)
		}
		// Send what was rendered, then abort the connection so the client
		// cannot take a truncated render for a whole one.
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}
	return nil
}

// fetch asks imgproxy for a render, retrying transient failures. A
// response other than 2xx becomes a core error with a public message.
func (h *Handler) fetch(ctx context.Context, u, accept string) (*http.Response, error) {
	backoff := retryBackoff
	for attempt := 0; ; attempt++ {
		resp, err := h.try(ctx, u, accept)
		retry := false
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return nil, fmt.Errorf("render: %w", ctx.Err())
			}
			retry = true
		case resp.StatusCode == http.StatusRequestTimeout, resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 500:
			retry = true
		}
		if !retry || attempt == maxRetries {
			if err != nil {
				return nil, &core.Error{Code: core.CodeInternalError, Status: http.StatusInternalServerError, Message: transform.MessageInternal, Err: err}
			}
			if resp.StatusCode/100 == 2 {
				return resp, nil
			}
			return nil, imgproxyError(resp)
		}
		if resp != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("render: %w", ctx.Err())
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, maxBackoff)
	}
}

// try sends one imgproxy request. Its timeout covers the response headers;
// the body streams under the request's own context.
func (h *Handler) try(ctx context.Context, u, accept string) (*http.Response, error) {
	ctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("render: %w", err)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	timer := time.AfterFunc(h.cfg.Timeout, cancel)
	resp, err := h.client.Do(req)
	if !timer.Stop() || err != nil {
		cancel()
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err == nil {
			err = context.DeadlineExceeded
		}
		return nil, fmt.Errorf("render: imgproxy: %w", err)
	}
	resp.Body = cancelOnClose{resp.Body, cancel}
	return resp, nil
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

func imgproxyError(resp *http.Response) error {
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	status, message := transform.MapError(resp.StatusCode, string(body))
	code := core.CodeInvalidRequest
	if status > 499 {
		code = core.CodeInternalError
	}
	return &core.Error{Code: code, Status: status, Message: message, Err: fmt.Errorf("imgproxy: %d %s", resp.StatusCode, body)}
}

// queryOptions reads the transformations of the query string.
func queryOptions(r *http.Request) (transform.Options, error) {
	q := r.URL.Query()
	var o transform.Options
	ints := []struct {
		name string
		dst  *int
	}{{"width", &o.Width}, {"height", &o.Height}, {"quality", &o.Quality}}
	for _, p := range ints {
		if v := q.Get(p.name); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				return o, core.InvalidParameter(p.name, p.name+" must be an integer")
			}
			*p.dst = n
		}
	}
	floats := []struct {
		name string
		dst  **float64
	}{{"x_offset", &o.XOffset}, {"y_offset", &o.YOffset}}
	for _, p := range floats {
		if v := q.Get(p.name); v != "" {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return o, core.InvalidParameter(p.name, p.name+" must be a number")
			}
			*p.dst = &f
		}
	}
	o.Resize, o.Format, o.Gravity = q.Get("resize"), q.Get("format"), q.Get("gravity")
	if err := o.Validate(); err != nil {
		return o, invalidOptions(err)
	}
	return o, nil
}

func invalidOptions(err error) error {
	msg := err.Error()
	if errors.Is(err, transform.ErrInvalidOptions) {
		msg = strings.TrimPrefix(msg, transform.ErrInvalidOptions.Error()+"\n")
	}
	return core.InvalidParameter("", msg).Wrap(err)
}
