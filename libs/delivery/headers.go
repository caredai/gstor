package delivery

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/caredai/gstor/libs/media"
)

// The opaque content-encoding protocol lets a gateway in front of gstor ask
// for stored Content-Encoding to be reported in a separate header, so that
// the gateway does not decode the body.
const (
	// EncodingProtocolHeader is the request header that selects the protocol.
	EncodingProtocolHeader = "Gstor-Encoding-Protocol"
	// OpaqueEncodingProtocol is the protocol value that enables it.
	OpaqueEncodingProtocol = "opaque-v1"
	// StoredContentEncodingHeader carries the stored Content-Encoding when
	// the protocol is enabled.
	StoredContentEncodingHeader = "Gstor-Content-Encoding"
)

// UsesOpaqueEncoding reports whether the request selects the opaque
// content-encoding protocol.
func UsesOpaqueEncoding(req http.Header) bool {
	return req.Get(EncodingProtocolHeader) == OpaqueEncodingProtocol
}

// WithEncodingProtocolVary adds the protocol header to a Vary value.
func WithEncodingProtocolVary(vary string) string {
	if vary == "" {
		return EncodingProtocolHeader
	}
	return vary + ", " + EncodingProtocolHeader
}

// CachePolicy holds the server-wide caching settings of downloads.
type CachePolicy struct {
	// ETagHeaders names the request headers that may carry the client's
	// cached entity-tag, in order. Empty means If-None-Match.
	ETagHeaders []string
	// SMaxAge is added as s-maxage when the client revalidates; 0 disables it.
	SMaxAge int64
	// StaleWhileRevalidate is added as stale-while-revalidate; 0 disables it.
	StaleWhileRevalidate int64
	// StaleIfError is added as stale-if-error; 0 disables it.
	StaleIfError int64
}

// Asset describes the representation being sent.
type Asset struct {
	// Status is the response status; 0 means 200.
	Status          int
	ContentType     string
	ETag            string
	CacheControl    string
	ContentEncoding string
	Vary            string
	ContentRange    string
	LastModified    time.Time
	// ContentLength is the body length; negative when unknown.
	ContentLength int64
	// Transformations lists the applied image transformations.
	Transformations []string
}

// Delivery holds the per-request choices that shape the headers.
type Delivery struct {
	// Download asks for an attachment Content-Disposition; nil for inline.
	// An empty name gives a bare attachment disposition.
	Download *string
	// Expires is set on signed-URL responses, which then carry no cache
	// directives beyond no-transform.
	Expires string
	// XRobotsTag overrides the default "none" when it is a valid value.
	XRobotsTag string
	// Head selects the cache directives of a HEAD request.
	Head bool
}

// WriteHeaders writes the headers of a download response to dst and returns
// its status. req holds the request headers.
func (p CachePolicy) WriteHeaders(dst, req http.Header, a Asset, d Delivery) int {
	status := a.Status
	if status == 0 {
		status = http.StatusOK
	}
	xRobotsTag := "none"
	if d.XRobotsTag != "" && media.CheckXRobotsTag(d.XRobotsTag) == nil {
		xRobotsTag = d.XRobotsTag
	}
	dst.Set("Accept-Ranges", "bytes")
	if ct := normalizeContentType(a.ContentType); ct != "" {
		dst.Set("Content-Type", ct)
	}
	if a.ETag != "" {
		dst.Set("ETag", a.ETag)
	}
	dst.Set("X-Robots-Tag", xRobotsTag)
	if a.ContentEncoding != "" {
		name := "Content-Encoding"
		if UsesOpaqueEncoding(req) {
			name = StoredContentEncodingHeader
		}
		dst.Set(name, a.ContentEncoding)
	}
	if !a.LastModified.IsZero() {
		dst.Set("Last-Modified", a.LastModified.UTC().Format(http.TimeFormat))
	}
	if a.ContentLength >= 0 {
		dst.Set("Content-Length", strconv.FormatInt(a.ContentLength, 10))
	}
	switch {
	case d.Expires != "":
		dst.Set("Expires", d.Expires)
		if HasDirective(a.CacheControl, "no-transform") {
			dst.Set("Cache-Control", "no-transform")
		}
	case d.Head:
		p.setCacheControl(dst, p.headCacheControl(req, a))
	default:
		p.setCacheControl(dst, p.getCacheControl(req, a))
	}
	vary := a.Vary
	if a.ContentEncoding != "" {
		vary = WithEncodingProtocolVary(vary)
	}
	if vary != "" {
		dst.Set("Vary", vary)
	}
	if a.ContentRange != "" {
		dst.Set("Content-Range", a.ContentRange)
	}
	if len(a.Transformations) > 0 {
		dst.Set("X-Transformations", strings.Join(a.Transformations, ","))
	}
	if d.Download != nil {
		dst.Set("Content-Disposition", ContentDisposition(*d.Download))
	}
	return status
}

// WriteNotModified writes the headers of a 304 raised by the backend before
// any representation metadata is known.
func WriteNotModified(dst http.Header) {
	dst.Set("Vary", EncodingProtocolHeader)
}

func (p CachePolicy) clientETag(req http.Header) string {
	names := p.ETagHeaders
	if len(names) == 0 {
		names = []string{"If-None-Match"}
	}
	for _, name := range names {
		if v := strings.Join(req.Values(name), ", "); v != "" {
			return v
		}
	}
	return ""
}

func (p CachePolicy) getCacheControl(req http.Header, a Asset) []string {
	etag := p.clientETag(req)
	var directives []string
	if etag != "" && p.SMaxAge > 0 {
		directives = append(directives, "s-maxage="+strconv.FormatInt(p.SMaxAge, 10))
	}
	if p.StaleWhileRevalidate > 0 {
		directives = append(directives, "stale-while-revalidate="+strconv.FormatInt(p.StaleWhileRevalidate, 10))
	} else if etag != "" && a.Status != http.StatusNotModified &&
		(a.ETag == "" || !MatchETag(etag, a.ETag, MatchOptions{NoWildcard: true})) {
		directives = append(directives, "stale-while-revalidate=30")
	}
	if p.StaleIfError > 0 {
		directives = append(directives, "stale-if-error="+strconv.FormatInt(p.StaleIfError, 10))
	}
	return MergeDirectives([]string{a.CacheControl}, directives...)
}

func (p CachePolicy) headCacheControl(req http.Header, a Asset) []string {
	etag := p.clientETag(req)
	base := []string{a.CacheControl}
	switch {
	case etag == "":
		return base
	case a.ETag == "" || !MatchETag(etag, a.ETag, MatchOptions{NoWildcard: true}):
		return MergeDirectives(base, "must-revalidate")
	case p.SMaxAge > 0:
		return MergeDirectives(base, "s-maxage="+strconv.FormatInt(p.SMaxAge, 10))
	}
	return base
}

func (p CachePolicy) setCacheControl(dst http.Header, values []string) {
	if v := joinDirectives(values); v != "" {
		dst.Set("Cache-Control", v)
	}
}

// normalizeContentType serves HTML as plain text, so that stored objects
// cannot run script in the storage origin.
func normalizeContentType(contentType string) string {
	if strings.Contains(strings.ToLower(contentType), "text/html") {
		return "text/plain"
	}
	return contentType
}

// ContentDisposition returns an attachment disposition for a download name
// (RFC 6266). filename carries a printable-ASCII fallback, quoted when it is
// not a token; filename* carries the name percent-encoded (RFC 8187).
func ContentDisposition(name string) string {
	if name == "" {
		return "attachment;"
	}
	return "attachment; filename=" + filenameFallback(name) + "; filename*=UTF-8''" + encodeExtValue(name)
}

func filenameFallback(name string) string {
	var b strings.Builder
	token := true
	for _, r := range name {
		if r < 0x20 || r > 0x7e || r == '"' || r == '\\' {
			r = '_'
		}
		b.WriteRune(r)
		token = token && isTokenChar(byte(r))
	}
	if token {
		return b.String()
	}
	return `"` + b.String() + `"`
}

func isTokenChar(c byte) bool {
	switch {
	case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		return true
	}
	return strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
}

// encodeExtValue percent-encodes everything but the unreserved characters
// that are also RFC 8187 attr-chars.
func encodeExtValue(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("-_.!~", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&15])
	}
	return b.String()
}
