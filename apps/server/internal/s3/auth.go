package s3

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/sigv4"
)

// Streaming payload limits of the S3 protocol.
const (
	maxChunkSize       = 8 << 20
	maxChunkHeaderLine = 256
)

// authenticate verifies a header or presigned signature and resolves the
// caller. Presigned x-amz-* query parameters then become headers.
func (h *Handler) authenticate(c *call) error {
	now := c.req.Now()
	var sig *sigv4.Signature
	var err error
	presigned := false
	switch {
	case sigv4.IsAuthorizationHeader(c.r.Header.Get("Authorization")):
		sig, err = sigv4.ParseAuthorization(c.r.Header, now)
	case sigv4.IsPresignedQuery(c.q):
		sig, err = sigv4.ParseQuery(c.q, now)
		presigned = true
	default:
		return core.AccessDenied("Missing signature")
	}
	if err != nil {
		return err
	}
	if err := h.verify(c, sig, ""); err != nil {
		return err
	}
	c.signed = make(map[string]bool, len(sig.SignedHeaders))
	for _, name := range sig.SignedHeaders {
		c.signed[strings.ToLower(name)] = true
	}
	if presigned && c.q.Has("X-Amz-Signature") {
		return c.hoist()
	}
	return nil
}

// presignAuthParams are the query parameters of the signature itself.
var presignAuthParams = map[string]bool{
	"x-amz-algorithm": true, "x-amz-credential": true, "x-amz-date": true, "x-amz-expires": true,
	"x-amz-signedheaders": true, "x-amz-signature": true, "x-amz-security-token": true,
}

// hoist copies the x-amz-* query parameters of a presigned request into
// its headers, where the commands look for them. They count as signed.
func (c *call) hoist() error {
	for k, v := range c.q {
		name := strings.ToLower(k)
		if !strings.HasPrefix(name, "x-amz-") || presignAuthParams[name] {
			continue
		}
		if len(v) > 1 {
			return core.InvalidRequest(fmt.Sprintf("The %q query parameter must have a single string value", k))
		}
		c.r.Header.Set(name, v[0])
		c.signed[name] = true
	}
	return nil
}

// verify checks sig against the request with the credential it names and
// sets the caller. bucket is the bucket of a POST policy.
func (h *Handler) verify(c *call, sig *sigv4.Signature, bucket string) error {
	ctx := c.r.Context()
	tenant := c.req.Tenant
	var secret string
	var principal func() (core.Principal, error)
	if sig.SessionToken != "" {
		// A session: the access key and secret are the tenant ID, and the
		// token is a user JWT of the tenant.
		if sig.Scope.AccessKey != tenant.ID {
			return core.AccessDenied("Invalid Access Key")
		}
		secret = tenant.ID
		principal = func() (core.Principal, error) {
			// A session token that does not verify denies access, as the
			// signature of the session would.
			p, err := c.req.Authenticate(sig.SessionToken)
			if e, ok := errors.AsType[*core.Error](err); ok && e.Code == core.CodeInvalidJWT {
				return p, core.AccessDenied(e.Message).Wrap(err)
			}
			return p, err
		}
	} else {
		cred, err := tenant.S3Credentials(ctx, sig.Scope.AccessKey)
		if err != nil {
			return err
		}
		secret = cred.SecretKey
		principal = func() (core.Principal, error) {
			raw, err := json.Marshal(cred.Claims)
			if err != nil {
				return core.Principal{}, err
			}
			return core.PrincipalFromClaims(raw)
		}
	}
	v := sigv4.Verifier{
		AccessKey: sig.Scope.AccessKey, Secrets: []string{secret}, Region: h.cfg.Region, Service: "s3",
		EnforceRegion: h.cfg.EnforceRegion, PublicHost: h.cfg.PublicHost,
		AllowForwarded: h.cfg.AllowForwarded, ForwardedHostHeader: h.cfg.ForwardedHostHeader,
	}
	m, err := v.Verify(sig, sigv4.Request{
		Method: c.r.Method, Target: c.r.RequestURI, Query: c.q, Header: c.r.Header, Host: c.r.Host,
		Chunked: len(c.r.TransferEncoding) > 0, Bucket: bucket,
	}, c.req.Now())
	if err != nil {
		return err
	}
	p, err := principal()
	if err != nil {
		return err
	}
	if p.Role == "" {
		p.Role = core.RoleService
	}
	c.principal, c.sig, c.match = p, sig, m
	return nil
}

// guardSigned refuses x-amz-* headers the signature does not cover.
func (c *call) guardSigned(names ...string) error {
	if c.signed == nil {
		return nil
	}
	check := func(name string) error {
		if c.r.Header.Get(name) != "" && !c.signed[name] {
			return core.AccessDenied(`The "` + name + `" header must be included in the request's SignedHeaders`)
		}
		return nil
	}
	if len(names) > 0 {
		for _, n := range names {
			if err := check(n); err != nil {
				return err
			}
		}
		return nil
	}
	for k := range c.r.Header {
		name := strings.ToLower(k)
		if !strings.HasPrefix(name, "x-amz-") || name == "x-amz-content-sha256" || name == "x-amz-cf-id" {
			continue
		}
		if err := check(name); err != nil {
			return err
		}
	}
	return nil
}

// body returns the request payload and its length, decoding a streaming
// (aws-chunked) payload; required makes an unknown length fail.
func (c *call) body(required bool) (io.Reader, int64, error) {
	sha := c.r.Header.Get("X-Amz-Content-Sha256")
	if !sigv4.IsStreaming(sha) {
		if required && c.r.ContentLength < 0 {
			return nil, 0, core.MissingContentLength()
		}
		body, err := c.verified(c.r.Body, c.r.ContentLength, nil)
		return body, c.r.ContentLength, err
	}
	decoded := c.r.Header.Get("X-Amz-Decoded-Content-Length")
	size, err := strconv.ParseInt(decoded, 10, 64)
	if decoded == "" || err != nil || size < 0 {
		return nil, 0, core.MissingContentLength()
	}
	var trailers []string
	for t := range strings.SplitSeq(c.r.Header.Get("X-Amz-Trailer"), ",") {
		if t = strings.TrimSpace(t); t != "" {
			trailers = append(trailers, t)
		}
	}
	cr, err := sigv4.NewChunkReader(c.r.Body, sigv4.ChunkOptions{
		Algorithm: sha, MaxChunkSize: maxChunkSize, MaxHeaderLength: maxChunkHeaderLine,
		TrailerNames: trailers, Match: c.match, Signature: c.sig,
	})
	if err != nil {
		return nil, 0, err
	}
	body, err := c.verified(&exactReader{r: cr, n: size}, size, cr.Trailers)
	return body, size, err
}

// exactReader fails a body shorter or longer than its declared length.
type exactReader struct {
	r io.Reader
	n int64
}

func (e *exactReader) Read(p []byte) (int, error) {
	if e.n <= 0 {
		var b [1]byte
		k, err := e.r.Read(b[:])
		if k > 0 {
			return 0, &core.Error{Code: core.CodeEntityTooLarge, Status: http.StatusRequestEntityTooLarge, Message: "The request body is longer than x-amz-decoded-content-length"}
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		return 0, io.EOF
	}
	if int64(len(p)) > e.n {
		p = p[:e.n]
	}
	k, err := e.r.Read(p)
	e.n -= int64(k)
	if errors.Is(err, io.EOF) && e.n > 0 {
		return k, &core.Error{Code: core.CodeEntityTooSmall, Status: http.StatusBadRequest, Message: "The request body is shorter than x-amz-decoded-content-length"}
	}
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return k, err
}
