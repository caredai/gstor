package sigv4

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// unsignableHeaders are never part of a canonical request, even when a
// client lists them in SignedHeaders.
var unsignableHeaders = map[string]bool{
	"authorization":     true,
	"connection":        true,
	"expect":            true,
	"from":              true,
	"keep-alive":        true,
	"max-forwards":      true,
	"pragma":            true,
	"referer":           true,
	"te":                true,
	"trailer":           true,
	"transfer-encoding": true,
	"upgrade":           true,
	"user-agent":        true,
	"x-amzn-trace-id":   true,
}

// Verifier recomputes signatures with the server's credentials.
type Verifier struct {
	// AccessKey is the access key the client must sign with.
	AccessKey string
	// Secrets are the secret keys tried in order; more than one allows a
	// rotation or, for session tokens, a legacy secret.
	Secrets []string
	// Region is the server's region.
	Region string
	// Service is the signed service name, "s3" or "s3vectors".
	Service string
	// EnforceRegion refuses a scope whose region is not Region. Otherwise
	// the client's region is used for "auto", "us-east-1", Region and "",
	// and Region for any other.
	EnforceRegion bool
	// PublicHost, when set, is the host the canonical request uses,
	// whatever the request's Host and forwarding headers say.
	PublicHost string
	// AllowForwarded takes the host from the RFC 7239 Forwarded header.
	AllowForwarded bool
	// ForwardedHostHeader is a non-standard header that carries the
	// client's host (such as one set by a proxy), tried before
	// X-Forwarded-Host.
	ForwardedHostHeader string
}

// Request is what the canonical request is built from.
type Request struct {
	Method string
	// Target is the request target as received (path and query, still
	// percent-encoded); only its path is used.
	Target string
	// Prefix is a path prefix stripped by a proxy in front of the server
	// and restored for signing.
	Prefix string
	// Query is the decoded query string.
	Query url.Values
	// Header holds the request headers.
	Header http.Header
	// Host is the Host header (net/http removes it from Header).
	Host string
	// Chunked reports a Transfer-Encoding: chunked body (net/http removes
	// the header).
	Chunked bool
	// PayloadHash is the hex SHA-256 of the body when the server computed
	// it; EmptySHA256 for a request without a body. Empty means unknown,
	// and the payload is then signed as UNSIGNED-PAYLOAD unless the client
	// sent x-amz-content-sha256.
	PayloadHash string
	// Bucket is the bucket named by the request path, which a POST policy
	// condition may constrain.
	Bucket string
}

// Match is a verified signature.
type Match struct {
	// SecretIndex is the index in Verifier.Secrets of the secret that
	// matched; the chunks of a streaming upload must match the same one.
	SecretIndex int
	// SigningKey is the key derived from that secret for the scope.
	SigningKey []byte
	// Scope is the scope the signature was computed for.
	Scope Scope
	// Policy is the decoded POST policy, for POST uploads.
	Policy *Policy
}

// Verify checks a client signature against the request. It returns a
// *Error with CodeSignatureDoesNotMatch when no secret matches.
func (v *Verifier) Verify(sig *Signature, req Request, now time.Time) (*Match, error) {
	if len(v.Secrets) == 0 {
		return nil, newError(CodeAccessDenied, "No secret key configured")
	}
	scope, err := v.scope(sig)
	if err != nil {
		return nil, err
	}

	var stringToSign string
	var policy *Policy
	if sig.Policy != nil {
		stringToSign = sig.Policy.Raw
	} else {
		canonical := v.CanonicalRequest(sig, req)
		sum := sha256.Sum256([]byte(canonical))
		stringToSign = Algorithm + "\n" + sig.LongDate + "\n" + scope.String() + "\n" + hex.EncodeToString(sum[:])
	}

	for i, secret := range v.Secrets {
		key := SigningKey(secret, scope.Date, scope.Region, scope.Service)
		if !hmac.Equal([]byte(sig.Signature), []byte(hex.EncodeToString(hmacSHA256(key, stringToSign)))) {
			continue
		}
		if sig.Policy != nil {
			p, err := ParsePolicy(sig.Policy.Raw)
			if err != nil {
				return nil, err
			}
			if err := p.CheckExpiration(now); err != nil {
				return nil, err
			}
			if err := p.CheckConditions(sig.Policy.Fields, req.Bucket); err != nil {
				return nil, err
			}
			policy = p
		}
		return &Match{SecretIndex: i, SigningKey: key, Scope: scope, Policy: policy}, nil
	}
	msg := "The request signature we calculated does not match the signature you provided. Check your key and signing method."
	if sig.SessionToken != "" {
		msg = "The request signature we calculated does not match the signature you provided, Check your credentials. The session token should be a valid JWT token"
	}
	return nil, newError(CodeSignatureDoesNotMatch, "%s", msg)
}

// scope validates the client's scope against the server's credentials and
// returns the scope to sign with.
func (v *Verifier) scope(sig *Signature) (Scope, error) {
	c := sig.Scope
	if c.AccessKey != v.AccessKey {
		return Scope{}, newError(CodeAccessDenied, "Invalid Access Key")
	}
	if v.EnforceRegion && c.Region != v.Region {
		return Scope{}, newError(CodeAccessDenied, "Invalid Region")
	}
	if c.Service != v.Service {
		return Scope{}, newError(CodeAccessDenied, "Invalid Service")
	}
	if len(sig.LongDate) < 8 || c.Date != sig.LongDate[:8] {
		return Scope{}, newError(CodeInvalidSignature, "Credential scope date does not match request date")
	}
	region := v.Region
	if !v.EnforceRegion {
		switch c.Region {
		case "auto", "us-east-1", v.Region, "":
			region = c.Region
		}
	}
	return Scope{AccessKey: c.AccessKey, Date: c.Date, Region: region, Service: v.Service}, nil
}

// CanonicalRequest builds the canonical request of a header or query
// signature.
func (v *Verifier) CanonicalRequest(sig *Signature, req Request) string {
	signed := make([]string, len(sig.SignedHeaders))
	for i, h := range sig.SignedHeaders {
		signed[i] = strings.ToLower(h)
	}
	slices.Sort(signed)

	var b strings.Builder
	b.WriteString(req.Method)
	b.WriteByte('\n')
	b.WriteString(canonicalURI(req.Target, req.Prefix))
	b.WriteByte('\n')
	b.WriteString(CanonicalQuery(req.Query))
	b.WriteByte('\n')
	for _, h := range signed {
		if line, ok := v.canonicalHeader(req, h); ok {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	b.WriteByte('\n')
	b.WriteString(strings.Join(signed, ";"))
	b.WriteByte('\n')
	b.WriteString(payloadHash(sig, req))
	return b.String()
}

func payloadHash(sig *Signature, req Request) string {
	switch {
	case sig.Presigned && req.Method == http.MethodGet:
		return UnsignedPayload
	case sig.ContentSHA256 != "":
		return sig.ContentSHA256
	case req.PayloadHash != "":
		return req.PayloadHash
	default:
		return UnsignedPayload
	}
}

func canonicalURI(target, prefix string) string {
	path, _, _ := strings.Cut(target, "?")
	p := strings.TrimRight(prefix, "/") + path
	if p == "" {
		return "/"
	}
	return p
}

// CanonicalQuery encodes a query string as signed: keys and values encoded
// per RFC 3986, sorted by key then value, without X-Amz-Signature.
func CanonicalQuery(q url.Values) string {
	pairs := make([]string, 0, len(q))
	for k, vs := range q {
		if k == "X-Amz-Signature" {
			continue
		}
		for _, v := range vs {
			pairs = append(pairs, URIEncode(k)+"="+URIEncode(v))
		}
	}
	slices.Sort(pairs)
	return strings.Join(pairs, "&")
}

// URIEncode percent-encodes every byte except the RFC 3986 unreserved
// characters, with uppercase hex digits.
func URIEncode(s string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexDigits[c>>4])
		b.WriteByte(hexDigits[c&15])
	}
	return b.String()
}

var spaces = regexp.MustCompile(`\s+`)

// headerValue trims each of a header's values, folds runs of whitespace and
// joins them with commas, as the canonical request requires. (Upstream trims
// the joined string instead, which differs only for repeated headers.)
func headerValue(h http.Header, name string) (string, bool) {
	vs, ok := h[http.CanonicalHeaderKey(name)]
	if !ok {
		return "", false
	}
	trimmed := make([]string, len(vs))
	for i, v := range vs {
		trimmed[i] = spaces.ReplaceAllString(strings.TrimSpace(v), " ")
	}
	return strings.Join(trimmed, ","), true
}

func (v *Verifier) canonicalHeader(req Request, name string) (string, bool) {
	if unsignableHeaders[name] {
		return "", false
	}
	switch name {
	case "host":
		return "host:" + v.host(req), true
	case "content-length":
		// A proxy may drop a signed Content-Length: 0; in HTTP/1.1 a request
		// without Content-Length or Transfer-Encoding has an empty body.
		value, ok := headerValue(req.Header, name)
		if !ok {
			if req.Chunked {
				return "", false
			}
			value = "0"
		}
		return "content-length:" + value, true
	case "accept-encoding":
		// Cloudflare rewrites Accept-Encoding; the original is kept in
		// X-Original-Accept-Encoding.
		if original, ok := headerValue(req.Header, "x-original-accept-encoding"); ok && original != "" {
			return "accept-encoding:" + original, true
		}
	}
	value, ok := headerValue(req.Header, name)
	if !ok {
		return "", false
	}
	return name + ":" + value, true
}

var (
	forwardedHost = regexp.MustCompile(`(?i)(?:^|[;,])\s*host=(?:"((?:[^\s"\\]|\\[^\s])+)"|([^";,\s=]+))\s*(?:[;,]|$)`)
	quotedPair    = regexp.MustCompile(`\\(.)`)
	trailingPort  = regexp.MustCompile(`:\d+$`)
)

func (v *Verifier) host(req Request) string {
	if v.PublicHost != "" {
		return v.PublicHost
	}
	if v.AllowForwarded {
		if fwd, ok := headerValue(req.Header, "forwarded"); ok {
			if m := forwardedHost.FindStringSubmatch(fwd); m != nil {
				h := m[2]
				if m[1] != "" {
					h = quotedPair.ReplaceAllString(m[1], "$1")
				}
				if h != "" {
					return strings.ToLower(h)
				}
			}
		}
	}
	if v.ForwardedHostHeader != "" {
		if h, ok := headerValue(req.Header, v.ForwardedHostHeader); ok && h != "" {
			return strings.ToLower(h)
		}
	}
	if xfh, ok := headerValue(req.Header, "x-forwarded-host"); ok && xfh != "" {
		port, _ := headerValue(req.Header, "x-forwarded-port")
		if port != "" && port != "443" && port != "80" {
			if !strings.Contains(xfh, ":") {
				return strings.ToLower(xfh) + ":" + port
			}
			return trailingPort.ReplaceAllString(xfh, ":"+port)
		}
		return strings.ToLower(xfh)
	}
	if req.Host != "" {
		return req.Host
	}
	h, _ := headerValue(req.Header, "host")
	return h
}

// SigningKey derives the key of a scope from a secret.
func SigningKey(secret, date, region, service string) []byte {
	k := hmacSHA256([]byte("AWS4"+secret), date)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, service)
	return hmacSHA256(k, "aws4_request")
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

// ChunkSignature computes the signature of one chunk of a streaming upload.
func ChunkSignature(key []byte, longDate string, scope Scope, previous, chunkHash string) string {
	s := "AWS4-HMAC-SHA256-PAYLOAD\n" + longDate + "\n" + scope.String() + "\n" + previous + "\n" + EmptySHA256 + "\n" + chunkHash
	return hex.EncodeToString(hmacSHA256(key, s))
}
