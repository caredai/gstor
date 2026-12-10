package sigv4

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The AWS documentation examples, "Signature Calculations for the
// Authorization Header" and "Authenticating Requests: Using Query
// Parameters" (Amazon S3 API Reference).
const (
	exampleAccessKey = "AKIAIOSFODNN7EXAMPLE"
	exampleSecret    = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
)

var exampleNow = time.Date(2013, 5, 24, 0, 5, 0, 0, time.UTC)

func exampleVerifier() *Verifier {
	return &Verifier{AccessKey: exampleAccessKey, Secrets: []string{exampleSecret}, Region: "us-east-1", Service: "s3"}
}

func codeOf(err error) Code {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func TestHeaderSignatureAWSExample(t *testing.T) {
	h := http.Header{}
	h.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=host;range;x-amz-content-sha256;x-amz-date,Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41")
	h.Set("Range", "bytes=0-9")
	h.Set("X-Amz-Content-Sha256", EmptySHA256)
	h.Set("X-Amz-Date", "20130524T000000Z")
	sig, err := ParseAuthorization(h, exampleNow)
	if err != nil {
		t.Fatal(err)
	}
	req := Request{Method: "GET", Target: "/test.txt", Header: h, Host: "examplebucket.s3.amazonaws.com", Query: url.Values{}}
	if _, err := exampleVerifier().Verify(sig, req, exampleNow); err != nil {
		t.Fatalf("Verify: got = %v, want = nil", err)
	}

	req.Header = h.Clone()
	req.Header.Set("Range", "bytes=0-10")
	if _, err := exampleVerifier().Verify(sig, req, exampleNow); codeOf(err) != CodeSignatureDoesNotMatch {
		t.Fatalf("tampered Range: got = %v, want = %s", err, CodeSignatureDoesNotMatch)
	}
}

func TestPresignedAWSExample(t *testing.T) {
	q, _ := url.ParseQuery("X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20130524%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20130524T000000Z&X-Amz-Expires=86400&X-Amz-SignedHeaders=host&X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404")
	sig, err := ParseQuery(q, exampleNow)
	if err != nil {
		t.Fatal(err)
	}
	req := Request{Method: "GET", Target: "/test.txt?" + q.Encode(), Header: http.Header{}, Host: "examplebucket.s3.amazonaws.com", Query: q}
	if _, err := exampleVerifier().Verify(sig, req, exampleNow); err != nil {
		t.Fatalf("Verify: got = %v, want = nil", err)
	}
	if _, err := ParseQuery(q, exampleNow.Add(25*time.Hour)); codeOf(err) != CodeExpiredToken {
		t.Fatalf("expired: got = %v, want = %s", err, CodeExpiredToken)
	}
}

func TestParseQueryExpires(t *testing.T) {
	base := url.Values{
		"X-Amz-Credential":    {"AK/20130524/us-east-1/s3/aws4_request"},
		"X-Amz-SignedHeaders": {"host"},
		"X-Amz-Signature":     {"00"},
		"X-Amz-Date":          {"20130524T000000Z"},
	}
	for _, tc := range []struct {
		expires string
		want    Code
	}{
		{"1", ""},
		{"604800", ""},
		{"604801", CodeInvalidSignature},
		{"0", CodeInvalidSignature},
		{"01", CodeInvalidSignature},
		{"1e3", CodeInvalidSignature},
		{"1000000", CodeInvalidSignature},
	} {
		q := url.Values{}
		for k, v := range base {
			q[k] = v
		}
		q.Set("X-Amz-Expires", tc.expires)
		_, err := ParseQuery(q, time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
		if got := codeOf(err); got != tc.want {
			t.Errorf("expires %q: got = %q, want = %q", tc.expires, got, tc.want)
		}
	}
}

func TestParseAuthorizationDates(t *testing.T) {
	now := time.Date(2024, 2, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		date string
		want Code
	}{
		{"20240201T120000Z", ""},
		{"20240201T114600Z", ""},
		{"20240201T114400Z", CodeRequestTimeTooSkewed},
		{"20240201T121600Z", CodeRequestTimeTooSkewed},
		{"20240230T120000Z", CodeInvalidSignature},
		{"2024-02-01T12:00:00Z", CodeInvalidSignature},
	} {
		h := http.Header{}
		h.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AK/20240201/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=00")
		h.Set("X-Amz-Date", tc.date)
		_, err := ParseAuthorization(h, now)
		if got := codeOf(err); got != tc.want {
			t.Errorf("date %q: got = %q, want = %q", tc.date, got, tc.want)
		}
	}
}

func TestParseAuthorizationMalformed(t *testing.T) {
	for _, auth := range []string{
		"",
		"AWS4-HMAC-SHA1 Credential=a/b/c/d/e,SignedHeaders=host,Signature=00",
		"AWS4-HMAC-SHA256 Credential=a/b/c/d,SignedHeaders=host,Signature=00",
		"AWS4-HMAC-SHA256 SignedHeaders=host,Signature=00",
	} {
		h := http.Header{}
		h.Set("Authorization", auth)
		h.Set("X-Amz-Date", "20130524T000000Z")
		if _, err := ParseAuthorization(h, exampleNow); codeOf(err) != CodeInvalidSignature {
			t.Errorf("%q: got = %v, want = %s", auth, err, CodeInvalidSignature)
		}
	}
}

func TestVerifyScope(t *testing.T) {
	sig := func(ak, date, region, service string) *Signature {
		return &Signature{Scope: Scope{ak, date, region, service}, LongDate: "20130524T000000Z", SignedHeaders: []string{"host"}, Signature: "00"}
	}
	enforce := exampleVerifier()
	enforce.EnforceRegion = true
	for _, tc := range []struct {
		name string
		v    *Verifier
		sig  *Signature
		want Code
	}{
		{"wrong access key", exampleVerifier(), sig("OTHER", "20130524", "us-east-1", "s3"), CodeAccessDenied},
		{"wrong service", exampleVerifier(), sig(exampleAccessKey, "20130524", "us-east-1", "s3vectors"), CodeAccessDenied},
		{"enforced region", enforce, sig(exampleAccessKey, "20130524", "auto", "s3"), CodeAccessDenied},
		{"scope date", exampleVerifier(), sig(exampleAccessKey, "20130523", "us-east-1", "s3"), CodeInvalidSignature},
		{"mismatch", exampleVerifier(), sig(exampleAccessKey, "20130524", "auto", "s3"), CodeSignatureDoesNotMatch},
	} {
		_, err := tc.v.Verify(tc.sig, Request{Method: "GET", Target: "/", Host: "h", Header: http.Header{}}, exampleNow)
		if got := codeOf(err); got != tc.want {
			t.Errorf("%s: got = %v, want = %s", tc.name, err, tc.want)
		}
	}
}

func TestVerifySecretRotation(t *testing.T) {
	v := exampleVerifier()
	v.Secrets = []string{"old-secret", exampleSecret}
	h := http.Header{}
	h.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=host;range;x-amz-content-sha256;x-amz-date,Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41")
	h.Set("Range", "bytes=0-9")
	h.Set("X-Amz-Content-Sha256", EmptySHA256)
	h.Set("X-Amz-Date", "20130524T000000Z")
	sig, _ := ParseAuthorization(h, exampleNow)
	m, err := v.Verify(sig, Request{Method: "GET", Target: "/test.txt", Header: h, Host: "examplebucket.s3.amazonaws.com"}, exampleNow)
	if err != nil || m.SecretIndex != 1 {
		t.Fatalf("got = %v %v, want = secret 1", m, err)
	}
}

func TestCanonicalHeaders(t *testing.T) {
	v := &Verifier{}
	sig := &Signature{SignedHeaders: []string{"Host", "content-length", "x-amz-meta-a", "user-agent", "accept-encoding", "x-absent"}, ContentSHA256: "abc"}
	h := http.Header{}
	h.Add("X-Amz-Meta-A", "  one   two ")
	h.Add("X-Amz-Meta-A", "three")
	h.Set("User-Agent", "ua")
	h.Set("Accept-Encoding", "br")
	h.Set("X-Original-Accept-Encoding", "gzip")
	h.Set("X-Forwarded-Host", "Example.COM")
	h.Set("X-Forwarded-Port", "8443")
	got := v.CanonicalRequest(sig, Request{Method: "PUT", Target: "/b/k%20x?uploads", Prefix: "/s3/", Query: url.Values{"uploads": {""}}, Header: h, Host: "internal"})
	want := "PUT\n/s3/b/k%20x\nuploads=\naccept-encoding:gzip\ncontent-length:0\nhost:example.com:8443\nx-amz-meta-a:one two,three\n\naccept-encoding;content-length;host;user-agent;x-absent;x-amz-meta-a\nabc"
	if got != want {
		t.Fatalf("got = %q\nwant = %q", got, want)
	}
}

func TestHosts(t *testing.T) {
	for _, tc := range []struct {
		name string
		v    Verifier
		h    map[string]string
		want string
	}{
		{"host", Verifier{}, nil, "internal:5000"},
		{"public", Verifier{PublicHost: "pub.example"}, map[string]string{"X-Forwarded-Host": "x"}, "pub.example"},
		{"forwarded quoted", Verifier{AllowForwarded: true}, map[string]string{"Forwarded": `for=1.2.3.4;host="A.example:9\"0"`}, `a.example:9"0`},
		{"forwarded token", Verifier{AllowForwarded: true}, map[string]string{"Forwarded": "proto=https;host=B.example"}, "b.example"},
		{"forwarded ignored", Verifier{}, map[string]string{"Forwarded": "host=b.example"}, "internal:5000"},
		{"custom header", Verifier{ForwardedHostHeader: "X-Original-Host"}, map[string]string{"X-Original-Host": "C.example"}, "c.example"},
		{"xfh default port", Verifier{}, map[string]string{"X-Forwarded-Host": "d.example", "X-Forwarded-Port": "443"}, "d.example"},
		{"xfh replaces port", Verifier{}, map[string]string{"X-Forwarded-Host": "d.example:1", "X-Forwarded-Port": "8080"}, "d.example:8080"},
	} {
		h := http.Header{}
		for k, v := range tc.h {
			h.Set(k, v)
		}
		if got := tc.v.host(Request{Header: h, Host: "internal:5000"}); got != tc.want {
			t.Errorf("%s: got = %q, want = %q", tc.name, got, tc.want)
		}
	}
}

func TestURIEncode(t *testing.T) {
	if got, want := URIEncode("a b/c!'()*~é"), "a%20b%2Fc%21%27%28%29%2A~%C3%A9"; got != want {
		t.Fatalf("got = %q, want = %q", got, want)
	}
	q := url.Values{"b": {"2", "1"}, "a": {"x y"}, "X-Amz-Signature": {"s"}}
	if got, want := CanonicalQuery(q), "a=x%20y&b=1&b=2"; got != want {
		t.Fatalf("got = %q, want = %q", got, want)
	}
}

// The streaming example of "Signature Calculations for the Authorization
// Header: Transferring Payload in Multiple Chunks".
func streamingExample(t testing.TB) (*Signature, *Match, []byte) {
	t.Helper()
	h := http.Header{}
	h.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=content-encoding;content-length;host;x-amz-content-sha256;x-amz-date;x-amz-decoded-content-length;x-amz-storage-class,Signature=4f232c4386841ef735655705268965c44a0e4690baa4adea153f7db9fa80a0a9")
	h.Set("X-Amz-Date", "20130524T000000Z")
	h.Set("X-Amz-Storage-Class", "REDUCED_REDUNDANCY")
	h.Set("Content-Encoding", "aws-chunked")
	h.Set("X-Amz-Decoded-Content-Length", "66560")
	h.Set("X-Amz-Content-Sha256", StreamingSigned)
	h.Set("Content-Length", "66824")
	sig, err := ParseAuthorization(h, exampleNow)
	if err != nil {
		t.Fatal(err)
	}
	m, err := exampleVerifier().Verify(sig, Request{Method: "PUT", Target: "/examplebucket/chunkObject.txt", Header: h, Host: "s3.amazonaws.com"}, exampleNow)
	if err != nil {
		t.Fatalf("seed signature: %v", err)
	}
	var body bytes.Buffer
	body.WriteString("10000;chunk-signature=ad80c730a21e5b8d04586a2213dd63b9a0e99e0e2307b0ade35a65485a288648\r\n")
	body.Write(bytes.Repeat([]byte{'a'}, 65536))
	body.WriteString("\r\n400;chunk-signature=0055627c9e194cb4542bae2aa5492e3c1575bbb81b612b7d234b86a503ef5497\r\n")
	body.Write(bytes.Repeat([]byte{'a'}, 1024))
	body.WriteString("\r\n0;chunk-signature=b6c6ea8a5354eaf15b3cb7646744f4275b71ea724fed81ceb9323e279d449df9\r\n\r\n")
	if body.Len() != 66824 {
		t.Fatalf("example body length: got = %d, want = 66824", body.Len())
	}
	return sig, m, body.Bytes()
}

func TestChunkReaderAWSExample(t *testing.T) {
	sig, m, body := streamingExample(t)
	r, err := NewChunkReader(bytes.NewReader(body), ChunkOptions{Algorithm: StreamingSigned, MaxChunkSize: 8 << 20, MaxHeaderLength: 256, Match: m, Signature: sig})
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 66560 || strings.Trim(string(got), "a") != "" {
		t.Fatalf("decoded: got = %d bytes, want = 66560 'a'", len(got))
	}

	tampered := bytes.Clone(body)
	tampered[200] = 'b'
	r, _ = NewChunkReader(bytes.NewReader(tampered), ChunkOptions{Algorithm: StreamingSigned, MaxChunkSize: 8 << 20, Match: m, Signature: sig})
	n, err := io.Copy(io.Discard, r)
	if codeOf(err) != CodeSignatureDoesNotMatch || n != 0 {
		t.Fatalf("tampered: got = %d bytes, %v; want = 0 bytes, %s", n, err, CodeSignatureDoesNotMatch)
	}
}

func TestChunkReaderMalformed(t *testing.T) {
	sig, m, body := streamingExample(t)
	opts := ChunkOptions{Algorithm: StreamingSigned, MaxChunkSize: 8 << 20, MaxHeaderLength: 256, Match: m, Signature: sig}
	for _, tc := range []struct {
		name string
		body []byte
		opts func(*ChunkOptions)
		want Code
	}{
		{"truncated data", body[:1000], nil, CodeInvalidRequest},
		{"missing final chunk", body[:len(body)-89], nil, CodeInvalidRequest},
		{"trailing data", append(bytes.Clone(body), 'x'), nil, CodeInvalidRequest},
		{"unsigned header", []byte("5\r\nhello\r\n0\r\n\r\n"), nil, CodeInvalidSignature},
		{"bad size", []byte("zz;chunk-signature=" + strings.Repeat("0", 64) + "\r\n"), nil, CodeInvalidRequest},
		{"short signature", []byte("5;chunk-signature=00\r\nhello\r\n"), nil, CodeInvalidRequest},
		{"header too long", []byte(strings.Repeat("0", 300)), nil, CodeEntityTooLarge},
		{"chunk too large", body, func(o *ChunkOptions) { o.MaxChunkSize = 1024 }, CodeEntityTooLarge},
		{"missing crlf", []byte("1;chunk-signature=" + strings.Repeat("0", 64) + "\r\nab"), nil, CodeInvalidRequest},
	} {
		o := opts
		if tc.opts != nil {
			tc.opts(&o)
		}
		r, err := NewChunkReader(bytes.NewReader(tc.body), o)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, r)
		if got := codeOf(err); got != tc.want {
			t.Errorf("%s: got = %v, want = %s", tc.name, err, tc.want)
		}
	}
	if _, err := NewChunkReader(nil, ChunkOptions{Algorithm: "STREAMING-OTHER"}); codeOf(err) != CodeInvalidRequest {
		t.Errorf("unknown algorithm: got = %v, want = %s", err, CodeInvalidRequest)
	}
}

func TestChunkReaderUnsignedTrailer(t *testing.T) {
	body := "5\r\nhello\r\n6\r\n world\r\n0\r\nx-amz-checksum-crc32:sOO8/Q==\r\nx-other: 1\r\n\r\n"
	r, err := NewChunkReader(strings.NewReader(body), ChunkOptions{Algorithm: StreamingUnsignedTrailer, MaxChunkSize: 1024, TrailerNames: []string{"X-Amz-Checksum-Crc32"}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil || string(got) != "hello world" {
		t.Fatalf("got = %q, %v; want = %q", got, err, "hello world")
	}
	if tr := r.Trailers(); len(tr) != 1 || tr["x-amz-checksum-crc32"] != "sOO8/Q==" {
		t.Fatalf("trailers: got = %v", tr)
	}

	// source: src/test/s3-protocol.test.ts:2425
	for _, body := range []string{"0\r\nx-amz-checksum-crc32:x\r\n", "0\r\n\r\n"} {
		r, _ = NewChunkReader(strings.NewReader(body), ChunkOptions{Algorithm: StreamingUnsignedTrailer, MaxChunkSize: 1024})
		if _, err := io.ReadAll(r); codeOf(err) != CodeInvalidRequest {
			t.Errorf("incomplete trailer %q: got = %v, want = %s", body, err, CodeInvalidRequest)
		}
	}
	r, _ = NewChunkReader(strings.NewReader("0\r\n\r\n\r\n"), ChunkOptions{Algorithm: StreamingUnsignedTrailer, MaxChunkSize: 1024})
	if _, err := io.ReadAll(r); err != nil || len(r.Trailers()) != 0 {
		t.Errorf("empty trailer section: got = %v %v, want = no trailers", err, r.Trailers())
	}
}

func TestChunkReaderSignedTrailer(t *testing.T) {
	sig := &Signature{Scope: Scope{exampleAccessKey, "20130524", "us-east-1", "s3"}, LongDate: "20130524T000000Z", Signature: strings.Repeat("1", 64)}
	m := &Match{SigningKey: SigningKey(exampleSecret, "20130524", "us-east-1", "s3"), Scope: sig.Scope}
	s1 := ChunkSignature(m.SigningKey, sig.LongDate, m.Scope, sig.Signature, sha256Hex("abc"))
	s2 := ChunkSignature(m.SigningKey, sig.LongDate, m.Scope, s1, EmptySHA256)
	body := "3;chunk-signature=" + s1 + "\r\nabc\r\n0;chunk-signature=" + s2 + "\r\nx-amz-checksum-sha256:abc\r\nx-amz-trailer-signature:00\r\n\r\n"
	r, _ := NewChunkReader(strings.NewReader(body), ChunkOptions{Algorithm: StreamingSignedTrailer, MaxChunkSize: 1024, TrailerNames: []string{"x-amz-checksum-sha256"}, Match: m, Signature: sig})
	got, err := io.ReadAll(r)
	if err != nil || string(got) != "abc" || r.Trailers()["x-amz-checksum-sha256"] != "abc" {
		t.Fatalf("got = %q %v %v", got, err, r.Trailers())
	}
}

func sha256Hex(s string) string { return hexSHA256([]byte(s)) }

func policyForm(t *testing.T, policy string, fields ...FormField) (*Signature, Request) {
	t.Helper()
	raw := base64.StdEncoding.EncodeToString([]byte(policy))
	key := SigningKey(exampleSecret, "20130524", "us-east-1", "s3")
	all := append([]FormField{
		{"X-Amz-Credential", exampleAccessKey + "/20130524/us-east-1/s3/aws4_request"},
		{"X-Amz-Date", "20130524T000000Z"},
		{"X-Amz-Algorithm", Algorithm},
		{"Policy", raw},
		{"X-Amz-Signature", hexHMAC(key, raw)},
	}, fields...)
	sig, err := ParseForm(all)
	if err != nil {
		t.Fatal(err)
	}
	return sig, Request{Method: "POST", Bucket: "photos"}
}

func TestPostPolicy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy string
		fields []FormField
		want   Code
	}{
		{
			"ok", `{"expiration":"2013-05-25T00:00:00Z","conditions":[{"bucket":"photos"},["starts-with","$key","user/"],["eq","$Content-Type","image/png"],["content-length-range",1,"100"]]}`,
			[]FormField{{"key", "user/a.png"}, {"Content-Type", "image/png"}, {"x-ignore-me", "1"}},
			"",
		},
		{"missing expiration", `{"conditions":[]}`, nil, CodeInvalidSignature},
		{"expired", `{"expiration":"2013-05-23T00:00:00Z","conditions":[]}`, nil, CodeExpiredToken},
		{"uncovered field", `{"expiration":"2013-05-25T00:00:00Z","conditions":[{"bucket":"photos"}]}`, []FormField{{"key", "a"}}, CodeAccessDenied},
		{"bucket mismatch", `{"expiration":"2013-05-25T00:00:00Z","conditions":[{"bucket":"other"}]}`, nil, CodeAccessDenied},
		{"prefix mismatch", `{"expiration":"2013-05-25T00:00:00Z","conditions":[{"bucket":"photos"},["starts-with","$key","user/"]]}`, []FormField{{"key", "admin/a"}}, CodeAccessDenied},
		{"content-type list", `{"expiration":"2013-05-25T00:00:00Z","conditions":[{"bucket":"photos"},["starts-with","$content-type","image/"]]}`, []FormField{{"content-type", "image/png, text/html,"}}, CodeAccessDenied},
		{"bad range", `{"expiration":"2013-05-25T00:00:00Z","conditions":[{"bucket":"photos"},["content-length-range",5,1]]}`, nil, CodeInvalidSignature},
		{"unsupported", `{"expiration":"2013-05-25T00:00:00Z","conditions":[["in","$key","a"]]}`, nil, CodeInvalidSignature},
		{"two keys", `{"expiration":"2013-05-25T00:00:00Z","conditions":[{"bucket":"photos","key":"a"}]}`, nil, CodeInvalidSignature},
		{"no dollar", `{"expiration":"2013-05-25T00:00:00Z","conditions":[["eq","key","a"]]}`, nil, CodeInvalidSignature},
	} {
		sig, req := policyForm(t, tc.policy, tc.fields...)
		m, err := exampleVerifier().Verify(sig, req, exampleNow)
		if got := codeOf(err); got != tc.want {
			t.Errorf("%s: got = %v, want = %s", tc.name, err, tc.want)
			continue
		}
		if tc.name == "ok" {
			lo, hi, ok, err := m.Policy.ContentLengthRange()
			if err != nil || !ok || lo != 1 || hi != 100 {
				t.Errorf("range: got = %d %d %v %v, want = 1 100", lo, hi, ok, err)
			}
		}
	}

	if _, err := ParseForm([]FormField{{"key", "a"}, {"KEY", "b"}}); codeOf(err) != CodeInvalidSignature {
		t.Errorf("duplicate field: got = %v, want = %s", err, CodeInvalidSignature)
	}
	sig, req := policyForm(t, `{"expiration":"2013-05-25T00:00:00Z","conditions":[{"bucket":"photos"}]}`)
	sig.Signature = strings.Repeat("0", 64)
	if _, err := exampleVerifier().Verify(sig, req, exampleNow); codeOf(err) != CodeSignatureDoesNotMatch {
		t.Errorf("forged policy signature: got = %v, want = %s", err, CodeSignatureDoesNotMatch)
	}
}

func hexSHA256(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func hexHMAC(key []byte, s string) string { return hex.EncodeToString(hmacSHA256(key, s)) }
