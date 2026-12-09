package sigv4

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Algorithm is the only signing algorithm accepted.
const Algorithm = "AWS4-HMAC-SHA256"

// Payload hashes with a special meaning in x-amz-content-sha256.
const (
	// UnsignedPayload marks a body whose hash is not signed.
	UnsignedPayload = "UNSIGNED-PAYLOAD"
	// EmptySHA256 is the hex SHA-256 of an empty body.
	EmptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

const (
	// MaxClockSkew is how far a request date may be from the server clock.
	MaxClockSkew = 15 * time.Minute
	// MaxPresignedExpiry is the longest X-Amz-Expires accepted (7 days).
	MaxPresignedExpiry = 604800 * time.Second

	longDateLayout  = "20060102T150405Z"
	shortDateLayout = "20060102"
)

// Scope is the credential scope of a signature:
// <access key>/<date>/<region>/<service>/aws4_request.
type Scope struct {
	AccessKey string
	Date      string // YYYYMMDD
	Region    string
	Service   string
}

func (s Scope) String() string {
	return s.Date + "/" + s.Region + "/" + s.Service + "/aws4_request"
}

// Signature is a client signature parsed from a request.
type Signature struct {
	Scope         Scope
	SignedHeaders []string // as sent, in the client's order
	Signature     string   // lowercase hex
	LongDate      string   // YYYYMMDD'T'HHMMSS'Z'
	ContentSHA256 string   // x-amz-content-sha256, empty when absent
	SessionToken  string   // x-amz-security-token, empty when absent
	Presigned     bool     // parsed from the query string
	Policy        *FormPolicy
}

// FormPolicy is the signed policy of a POST upload with the form fields it
// was submitted with.
type FormPolicy struct {
	Raw    string            // the base64 policy document, as signed
	Fields map[string]string // submitted fields by lowercase name, except file
}

// IsAuthorizationHeader reports whether an Authorization header value
// carries a Signature V4. A presigned request may carry an unrelated
// Authorization header, which must not override its query signature.
func IsAuthorizationHeader(value string) bool {
	return strings.HasPrefix(value, Algorithm+" ")
}

// ParseAuthorization parses the signature of the Authorization header.
func ParseAuthorization(h http.Header, now time.Time) (*Signature, error) {
	auth := h.Get("Authorization")
	if auth == "" {
		return nil, newError(CodeInvalidSignature, "Missing authorization header")
	}
	algorithm, rest, _ := strings.Cut(auth, " ")
	if algorithm != Algorithm {
		return nil, newError(CodeInvalidSignature, "Unsupported authorization type")
	}
	params := map[string]string{}
	for part := range strings.SplitSeq(rest, ",") {
		k, v, _ := strings.Cut(part, "=")
		params[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	credential, okC := params["Credential"]
	signedHeaders, okH := params["SignedHeaders"]
	signature, okS := params["Signature"]
	longDate := h.Get("X-Amz-Date")
	if !okC || !okH || !okS || longDate == "" {
		return nil, newError(CodeInvalidSignature, "Invalid signature format")
	}
	age, err := requestAge(longDate, now)
	if err != nil {
		return nil, err
	}
	if age > MaxClockSkew {
		return nil, newError(CodeRequestTimeTooSkewed, "The difference between the request time and the server's time is too large")
	}
	scope, err := parseCredential(credential)
	if err != nil {
		return nil, err
	}
	return &Signature{
		Scope:         scope,
		SignedHeaders: strings.Split(signedHeaders, ";"),
		Signature:     signature,
		LongDate:      longDate,
		ContentSHA256: h.Get("X-Amz-Content-Sha256"),
		SessionToken:  h.Get("X-Amz-Security-Token"),
	}, nil
}

// IsPresignedQuery reports whether a query string carries a presigned
// signature.
func IsPresignedQuery(q url.Values) bool { return q.Has("X-Amz-Credential") }

// ParseQuery parses the signature of a presigned URL and checks that it
// has not expired.
func ParseQuery(q url.Values, now time.Time) (*Signature, error) {
	credential, okC := single(q, "X-Amz-Credential")
	signedHeaders, okH := single(q, "X-Amz-SignedHeaders")
	signature, okS := single(q, "X-Amz-Signature")
	longDate, okD := single(q, "X-Amz-Date")
	expires, okE := single(q, "X-Amz-Expires")
	if !okC || !okH || !okS || !okD || !okE {
		return nil, newError(CodeInvalidSignature, "Invalid signature format")
	}
	if err := checkExpiration(longDate, expires, now); err != nil {
		return nil, err
	}
	scope, err := parseCredential(credential)
	if err != nil {
		return nil, err
	}
	return &Signature{
		Scope:         scope,
		SignedHeaders: strings.Split(signedHeaders, ";"),
		Signature:     signature,
		LongDate:      longDate,
		ContentSHA256: q.Get("X-Amz-Content-Sha256"),
		SessionToken:  q.Get("X-Amz-Security-Token"),
		Presigned:     true,
	}, nil
}

// FormField is one non-file field of a multipart POST upload, in the order
// submitted.
type FormField struct {
	Name  string
	Value string
}

// ParseForm parses the signature of a browser POST upload. The file field
// must not be among fields. A field name submitted twice, compared without
// case, is refused: the policy could not tell which value it covers.
func ParseForm(fields []FormField) (*Signature, error) {
	byName := make(map[string]string, len(fields))
	raw := make(map[string]string, len(fields))
	for _, f := range fields {
		name := strings.ToLower(f.Name)
		if _, dup := byName[name]; dup {
			return nil, newError(CodeInvalidSignature, "Duplicate form field in POST policy request")
		}
		byName[name] = f.Value
		raw[f.Name] = f.Value
	}
	credential, okC := raw["X-Amz-Credential"]
	signature, okS := raw["X-Amz-Signature"]
	longDate, okD := raw["X-Amz-Date"]
	policy, okP := raw["Policy"]
	if !okC || !okS || !okD || !okP {
		return nil, newError(CodeInvalidSignature, "Invalid signature format")
	}
	scope, err := parseCredential(credential)
	if err != nil {
		return nil, err
	}
	return &Signature{
		Scope:         scope,
		SignedHeaders: []string{},
		Signature:     signature,
		LongDate:      longDate,
		ContentSHA256: raw["X-Amz-Content-Sha256"],
		SessionToken:  raw["X-Amz-Security-Token"],
		Policy:        &FormPolicy{Raw: policy, Fields: byName},
	}, nil
}

func single(q url.Values, key string) (string, bool) {
	v, ok := q[key]
	if !ok || len(v) == 0 {
		return "", false
	}
	return v[0], true
}

func parseCredential(credential string) (Scope, error) {
	parts := strings.Split(credential, "/")
	if len(parts) != 5 {
		return Scope{}, newError(CodeInvalidSignature, "Invalid credentials")
	}
	return Scope{AccessKey: parts[0], Date: parts[1], Region: parts[2], Service: parts[3]}, nil
}

// parseLongDate parses a basic ISO 8601 date and refuses any other form,
// including normalized dates such as February 30.
func parseLongDate(longDate string) (time.Time, error) {
	t, err := time.Parse(longDateLayout, longDate)
	if err != nil || t.Format(longDateLayout) != longDate {
		return time.Time{}, newError(CodeInvalidSignature, "Invalid request date")
	}
	return t, nil
}

// requestAge returns how long ago the request was signed; a date more than
// MaxClockSkew in the future is refused.
func requestAge(longDate string, now time.Time) (time.Duration, error) {
	t, err := parseLongDate(longDate)
	if err != nil {
		return 0, err
	}
	age := now.Sub(t)
	if age < -MaxClockSkew {
		return 0, newError(CodeRequestTimeTooSkewed, "The difference between the request time and the server's time is too large")
	}
	return age, nil
}

func checkExpiration(longDate, expires string, now time.Time) error {
	if !validExpires(expires) {
		return newError(CodeInvalidSignature, "Invalid expiration")
	}
	seconds, _ := strconv.Atoi(expires)
	if time.Duration(seconds)*time.Second > MaxPresignedExpiry {
		return newError(CodeInvalidSignature, "Invalid expiration")
	}
	age, err := requestAge(longDate, now)
	if err != nil {
		return err
	}
	if age > time.Duration(seconds)*time.Second {
		return newError(CodeExpiredToken, "The provided token has expired")
	}
	return nil
}

// validExpires accepts 1 to 6 digits without a leading zero.
func validExpires(s string) bool {
	if len(s) == 0 || len(s) > 6 || s[0] < '1' || s[0] > '9' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
