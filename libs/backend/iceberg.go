package backend

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/caredai/gstor/libs/core"
)

// DefaultIcebergTimeout bounds a request to an Iceberg catalog.
const DefaultIcebergTimeout = time.Minute

// IcebergRESTConfig configures an IcebergREST client.
type IcebergRESTConfig struct {
	// URL is the catalog's base URL, such as
	// https://s3tables.<region>.amazonaws.com/iceberg/v1.
	URL string
	// Token, when set, authorizes requests as a bearer token; otherwise
	// they are signed with SigV4 for the s3tables service.
	Token string
	// Region is the SigV4 region; "us-east-1" when empty.
	Region string
	// Credentials signs the requests. Nil uses AccessKeyID and
	// SecretAccessKey.
	Credentials     aws.CredentialsProvider
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	// Timeout bounds each request: zero means DefaultIcebergTimeout and a
	// negative value none.
	Timeout time.Duration
	// Strict requires error responses to carry an Iceberg error envelope
	// that agrees with their status, and confirms a HEAD 404 with a GET:
	// what cleanup needs before it takes a 404 as absence.
	Strict bool
	// HTTPClient sends the requests; nil uses http.DefaultClient.
	HTTPClient *http.Client
	// Now returns the current time; nil uses time.Now.
	Now func() time.Time
}

// IcebergREST is a core.IcebergCatalog on an Iceberg REST catalog, such as
// Amazon S3 Tables. Bodies pass through as bytes, so that large numbers
// keep their text.
type IcebergREST struct {
	cfg    IcebergRESTConfig
	signer *v4.Signer
}

var _ core.IcebergCatalog = (*IcebergREST)(nil)

// NewIcebergREST returns an Iceberg REST catalog client.
func NewIcebergREST(cfg IcebergRESTConfig) (*IcebergREST, error) {
	if cfg.URL == "" {
		return nil, errors.New("backend: Iceberg catalog URL is required")
	}
	cfg.URL = strings.TrimRight(cfg.URL, "/")
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	if cfg.Token == "" && cfg.Credentials == nil {
		if cfg.AccessKeyID == "" {
			return nil, errors.New("backend: Iceberg catalog credentials or token are required")
		}
		cfg.Credentials = credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, cfg.SessionToken)
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = DefaultIcebergTimeout
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &IcebergREST{cfg: cfg, signer: v4.NewSigner()}, nil
}

// With returns a copy of the client with other strictness and timeout; a
// zero timeout keeps the client's.
func (c *IcebergREST) With(strict bool, timeout time.Duration) *IcebergREST {
	cp := *c
	cp.cfg.Strict = strict
	if timeout != 0 {
		cp.cfg.Timeout = timeout
	}
	return &cp
}

// Kinds of resource a request concerns, for errors without an envelope.
const (
	icebergResource  = ""
	icebergNamespace = "namespace"
	icebergTable     = "table"
)

// restCall is one request to the catalog.
type restCall struct {
	method string
	// path is the escaped path below the base URL.
	path  string
	query url.Values
	body  []byte
	// concerns names the resource that a 404 or 409 is about.
	concerns string
	// required fails an empty response body.
	required bool
}

func seg(s string) string { return "/" + url.PathEscape(s) }

func nsPath(warehouse, namespace string) string {
	return seg(warehouse) + "/namespaces" + seg(namespace)
}

func tablePath(warehouse, namespace, table string) string {
	return nsPath(warehouse, namespace) + "/tables" + seg(table)
}

func pageQuery(pageToken string, pageSize int) url.Values {
	q := url.Values{}
	if pageToken != "" {
		q.Set("pageToken", pageToken)
	}
	if pageSize > 0 {
		q.Set("pageSize", strconv.Itoa(pageSize))
	}
	return q
}

// ListNamespaces implements core.IcebergCatalog.
func (c *IcebergREST) ListNamespaces(ctx context.Context, warehouse, pageToken string, pageSize int) ([]string, string, error) {
	data, err := c.do(ctx, restCall{
		method: http.MethodGet, path: seg(warehouse) + "/namespaces", query: pageQuery(pageToken, pageSize),
		concerns: icebergResource, required: true,
	})
	if err != nil {
		return nil, "", err
	}
	var out struct {
		Namespaces [][]string `json:"namespaces"`
		Next       *string    `json:"next-page-token"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, "", invalidCatalogJSON(err)
	}
	names := make([]string, 0, len(out.Namespaces))
	for _, n := range out.Namespaces {
		names = append(names, strings.Join(n, "."))
	}
	return names, deref(out.Next), nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// CreateNamespace implements core.IcebergCatalog.
func (c *IcebergREST) CreateNamespace(ctx context.Context, warehouse, namespace string) error {
	body, err := json.Marshal(map[string]any{"namespace": []string{namespace}, "properties": map[string]string{}})
	if err != nil {
		return fmt.Errorf("backend: encode namespace: %w", err)
	}
	_, err = c.do(ctx, restCall{
		method: http.MethodPost, path: seg(warehouse) + "/namespaces", body: body, concerns: icebergNamespace,
	})
	return err
}

// DropNamespace implements core.IcebergCatalog.
func (c *IcebergREST) DropNamespace(ctx context.Context, warehouse, namespace string) error {
	_, err := c.do(ctx, restCall{method: http.MethodDelete, path: nsPath(warehouse, namespace), concerns: icebergNamespace})
	return err
}

// ListTables implements core.IcebergCatalog.
func (c *IcebergREST) ListTables(ctx context.Context, warehouse, namespace, pageToken string, pageSize int) ([]string, string, error) {
	data, err := c.do(ctx, restCall{
		method: http.MethodGet, path: nsPath(warehouse, namespace) + "/tables", query: pageQuery(pageToken, pageSize),
		concerns: icebergNamespace, required: true,
	})
	if err != nil {
		return nil, "", err
	}
	var out struct {
		Identifiers []struct {
			Name string `json:"name"`
		} `json:"identifiers"`
		Next *string `json:"next-page-token"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, "", invalidCatalogJSON(err)
	}
	names := make([]string, len(out.Identifiers))
	for i, id := range out.Identifiers {
		names[i] = id.Name
	}
	return names, deref(out.Next), nil
}

// CreateTable implements core.IcebergCatalog.
func (c *IcebergREST) CreateTable(ctx context.Context, warehouse, namespace string, body json.RawMessage) (json.RawMessage, error) {
	return c.do(ctx, restCall{
		method: http.MethodPost, path: nsPath(warehouse, namespace) + "/tables", body: body,
		concerns: icebergTable, required: true,
	})
}

// LoadTable implements core.IcebergCatalog.
func (c *IcebergREST) LoadTable(ctx context.Context, warehouse, namespace, table, snapshots string) (json.RawMessage, error) {
	q := url.Values{}
	if snapshots != "" {
		q.Set("snapshots", snapshots)
	}
	return c.do(ctx, restCall{
		method: http.MethodGet, path: tablePath(warehouse, namespace, table), query: q,
		concerns: icebergTable, required: true,
	})
}

// TableExists implements core.IcebergCatalog.
func (c *IcebergREST) TableExists(ctx context.Context, warehouse, namespace, table string) error {
	_, err := c.do(ctx, restCall{method: http.MethodHead, path: tablePath(warehouse, namespace, table), concerns: icebergTable})
	return err
}

// UpdateTable implements core.IcebergCatalog.
func (c *IcebergREST) UpdateTable(ctx context.Context, warehouse, namespace, table string, body json.RawMessage) (json.RawMessage, error) {
	return c.do(ctx, restCall{
		method: http.MethodPost, path: tablePath(warehouse, namespace, table), body: body,
		concerns: icebergTable, required: true,
	})
}

// DropTable implements core.IcebergCatalog.
func (c *IcebergREST) DropTable(ctx context.Context, warehouse, namespace, table string, purge bool) error {
	q := url.Values{}
	if purge {
		q.Set("purgeRequested", "true")
	}
	_, err := c.do(ctx, restCall{method: http.MethodDelete, path: tablePath(warehouse, namespace, table), query: q, concerns: icebergTable})
	return err
}

func catalogError(message string, err error) error {
	return core.InternalError(message).Wrap(err)
}

func invalidCatalogJSON(err error) error {
	return catalogError("Invalid JSON response from Iceberg catalog", err)
}

var jsonContentType = regexp.MustCompile(`^\s*application/(?:json|[^;\s]+\+json)\s*(?:;|$)`)

// do sends a call and returns the body of a successful response: nil for
// HEAD and for an empty body.
func (c *IcebergREST) do(ctx context.Context, rc restCall) (json.RawMessage, error) {
	resp, data, err := c.send(ctx, rc)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		if c.cfg.Strict && rc.method == http.MethodHead && resp.StatusCode == http.StatusNotFound {
			// A HEAD 404 has no body to tell a missing table from a
			// missing warehouse: ask again with a GET.
			get := rc
			get.method = http.MethodGet
			if _, err := c.do(ctx, get); err != nil {
				return nil, err
			}
			return nil, nil
		}
		return nil, c.failure(rc, resp, data)
	}
	if rc.method == http.MethodHead {
		return nil, nil
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		if rc.required {
			return nil, core.InternalError("Iceberg catalog returned an empty response body")
		}
		return nil, nil
	}
	if !jsonContentType.MatchString(resp.Header.Get("Content-Type")) {
		return nil, core.InternalError("Unexpected non-JSON response from Iceberg catalog")
	}
	if !json.Valid(trimmed) {
		return nil, core.InternalError("Invalid JSON response from Iceberg catalog")
	}
	if rc.required && string(trimmed) == "null" {
		return nil, core.InternalError("Iceberg catalog returned an empty response body")
	}
	return trimmed, nil
}

// send signs and sends a call and reads its response body, except that of
// a successful HEAD.
func (c *IcebergREST) send(ctx context.Context, rc restCall) (*http.Response, []byte, error) {
	target := c.cfg.URL + rc.path
	if len(rc.query) > 0 {
		target += "?" + rc.query.Encode()
	}
	var cancel context.CancelFunc = func() {}
	parent := ctx
	if c.cfg.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, c.cfg.Timeout)
	}
	defer cancel()
	var body io.Reader
	if rc.body != nil {
		body = bytes.NewReader(rc.body)
	}
	req, err := http.NewRequestWithContext(ctx, rc.method, target, body)
	if err != nil {
		return nil, nil, catalogError("Invalid Iceberg catalog request", err)
	}
	req.Header.Set("Accept", "application/json")
	if rc.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if err := c.authorize(ctx, req, rc.body); err != nil {
		return nil, nil, err
	}
	resp, err := c.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, nil, networkError(parent, ctx, err)
	}
	defer resp.Body.Close()
	if rc.method == http.MethodHead && resp.StatusCode/100 == 2 {
		return resp, nil, nil
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, networkError(parent, ctx, err)
	}
	return resp, data, nil
}

// networkError classifies a failure to reach the catalog: a timeout, the
// caller's cancellation or a network error.
func networkError(parent, ctx context.Context, err error) error {
	switch {
	case parent.Err() != nil:
		return catalogError("Iceberg catalog request aborted", err)
	case ctx.Err() != nil:
		return catalogError("Iceberg catalog request timed out", err)
	}
	return catalogError("Network error reaching Iceberg catalog", err)
}

func (c *IcebergREST) authorize(ctx context.Context, req *http.Request, body []byte) error {
	if c.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
		return nil
	}
	creds, err := c.cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return catalogError("Failed to authorize Iceberg catalog request", err)
	}
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	req.Header.Set("X-Amz-Content-Sha256", hash)
	if err := c.signer.SignHTTP(ctx, creds, req, hash, "s3tables", c.cfg.Region, c.cfg.Now()); err != nil {
		return catalogError("Failed to authorize Iceberg catalog request", err)
	}
	return nil
}

// icebergEnvelope is the Iceberg REST error model.
type icebergEnvelope struct {
	Error *struct {
		Message *string         `json:"message"`
		Type    *string         `json:"type"`
		Code    json.RawMessage `json:"code"`
	} `json:"error"`
}

// parse returns the envelope's error, or nil when it does not follow the
// specification. A code that is not a positive integer becomes 500.
func (e icebergEnvelope) parse() *core.Error {
	if e.Error == nil || e.Error.Message == nil || e.Error.Type == nil || len(e.Error.Code) == 0 {
		return nil
	}
	raw := strings.TrimSpace(string(e.Error.Code))
	code := 0
	switch {
	case raw == "":
		return nil
	case raw[0] == '"':
		if s, err := strconv.Unquote(raw); err == nil {
			code, _ = strconv.Atoi(s)
		}
	case raw[0] == '-' || '0' <= raw[0] && raw[0] <= '9':
		if f, err := strconv.ParseFloat(raw, 64); err == nil && f == math.Trunc(f) && f < math.MaxInt32 {
			code = int(f)
		}
	default:
		return nil
	}
	if code <= 0 {
		code = http.StatusInternalServerError
	}
	return &core.Error{Code: core.Code(*e.Error.Type), Status: code, Message: *e.Error.Message}
}

// failure converts an error response.
func (c *IcebergREST) failure(rc restCall, resp *http.Response, data []byte) error {
	var envelope *core.Error
	if jsonContentType.MatchString(resp.Header.Get("Content-Type")) {
		var e icebergEnvelope
		if json.Unmarshal(data, &e) == nil {
			envelope = e.parse()
		}
	}
	if c.cfg.Strict && (envelope == nil || envelope.Status != resp.StatusCode) {
		return core.InternalError("Iceberg catalog error envelope is missing or disagrees with HTTP status").
			Wrap(fmt.Errorf("%s %s: HTTP %d: %s", rc.method, rc.path, resp.StatusCode, truncate(data)))
	}
	if envelope != nil {
		return envelope
	}
	return statusError(rc.concerns, resp.StatusCode)
}

func truncate(b []byte) string {
	if len(b) > 512 {
		b = b[:512]
	}
	return string(b)
}

// statusError is the error of a response without an envelope.
func statusError(concerns string, status int) *core.Error {
	e := func(typ, msg string) *core.Error {
		return &core.Error{Code: core.Code(typ), Status: status, Message: msg}
	}
	switch status {
	case http.StatusBadRequest:
		return e("BadRequestException", "HTTP 400")
	case http.StatusUnauthorized, http.StatusForbidden:
		return e("NotAuthorizedException", http.StatusText(status))
	case http.StatusNotFound:
		switch concerns {
		case icebergTable:
			return e(string(core.CodeNoSuchTable), "Table not found")
		case icebergNamespace:
			return e(string(core.CodeNoSuchNamespace), "Namespace not found")
		}
		return e(string(core.CodeNoSuchNamespace), "Resource not found")
	case http.StatusNotAcceptable:
		return e("UnsupportedOperationException", http.StatusText(status))
	case http.StatusConflict:
		switch concerns {
		case icebergTable:
			return e(string(core.CodeIcebergAlreadyExists), "Table already exists")
		case icebergNamespace:
			return e(string(core.CodeIcebergAlreadyExists), "Namespace already exists")
		}
		return e(string(core.CodeIcebergAlreadyExists), "Resource already exists")
	case 419:
		return e("AuthenticationTimeoutException", "Authentication timeout")
	case http.StatusUnprocessableEntity:
		return e("UnprocessableEntityException", http.StatusText(status))
	case http.StatusServiceUnavailable:
		return e("SlowDownException", http.StatusText(status))
	}
	if status >= 500 {
		return e("InternalServerError", "Internal server error")
	}
	return e("InternalServerError", "HTTP "+strconv.Itoa(status))
}
