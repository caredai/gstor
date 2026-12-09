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
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/vector"
)

// S3VectorsMaxDimension and S3VectorsMaxTopK are the limits of Amazon S3
// Vectors.
const (
	S3VectorsMaxDimension = vector.MaxDimension
	S3VectorsMaxTopK      = vector.MaxQueryTopK
)

// S3VectorsConfig configures an S3Vectors engine.
type S3VectorsConfig struct {
	// Region is the service's region; "us-east-1" when empty.
	Region string
	// Endpoint is the service URL; empty uses
	// https://s3vectors.<region>.api.aws.
	Endpoint string
	// Credentials signs the requests. Nil uses AccessKeyID and
	// SecretAccessKey.
	Credentials     aws.CredentialsProvider
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	// HTTPClient sends the requests; nil uses http.DefaultClient.
	HTTPClient *http.Client
	// Now returns the current time; nil uses time.Now.
	Now func() time.Time
}

// S3Vectors is a core.VectorEngine on Amazon S3 Vectors. Its buckets are
// the shards; they are provisioned outside gstor. It speaks the service's
// REST-JSON protocol directly, so that numbers in responses keep their
// text.
type S3Vectors struct {
	cfg    S3VectorsConfig
	signer *v4.Signer
}

var _ core.VectorEngine = (*S3Vectors)(nil)

// NewS3Vectors returns an S3 Vectors engine.
func NewS3Vectors(cfg S3VectorsConfig) (*S3Vectors, error) {
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	if cfg.Endpoint == "" {
		cfg.Endpoint = "https://s3vectors." + cfg.Region + ".api.aws"
	}
	cfg.Endpoint = strings.TrimSuffix(cfg.Endpoint, "/")
	if cfg.Credentials == nil {
		if cfg.AccessKeyID == "" {
			return nil, errors.New("backend: S3 Vectors credentials are required")
		}
		cfg.Credentials = credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, cfg.SessionToken)
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &S3Vectors{cfg: cfg, signer: v4.NewSigner()}, nil
}

// MaxDimension implements core.VectorEngine.
func (*S3Vectors) MaxDimension() int { return S3VectorsMaxDimension }

// MaxTopK implements core.VectorEngine.
func (*S3Vectors) MaxTopK() int { return S3VectorsMaxTopK }

type s3vIndex struct {
	VectorBucketName string `json:"vectorBucketName"`
	IndexName        string `json:"indexName"`
}

func indexOf(at core.PhysicalIndex) s3vIndex {
	return s3vIndex{VectorBucketName: at.Bucket, IndexName: at.Index}
}

type s3vData struct {
	Float32 []float32 `json:"float32"`
}

type s3vVector struct {
	Key      string          `json:"key"`
	Data     *s3vData        `json:"data,omitempty"`
	Metadata json.RawMessage `json:"metadata,omitempty"`
}

// CreateIndex implements core.VectorEngine.
func (s *S3Vectors) CreateIndex(ctx context.Context, at core.PhysicalIndex, cfg vector.IndexConfig) error {
	type metadataConfiguration struct {
		NonFilterableMetadataKeys []string `json:"nonFilterableMetadataKeys"`
	}
	in := struct {
		s3vIndex
		DataType              vector.DataType        `json:"dataType"`
		Dimension             int                    `json:"dimension"`
		DistanceMetric        vector.DistanceMetric  `json:"distanceMetric"`
		MetadataConfiguration *metadataConfiguration `json:"metadataConfiguration,omitempty"`
	}{s3vIndex: indexOf(at), DataType: cfg.DataType, Dimension: cfg.Dimension, DistanceMetric: cfg.DistanceMetric}
	if len(cfg.NonFilterableKeys) > 0 {
		in.MetadataConfiguration = &metadataConfiguration{NonFilterableMetadataKeys: cfg.NonFilterableKeys}
	}
	return s.call(ctx, "CreateIndex", "vector-index", at, in, nil)
}

// DeleteIndex implements core.VectorEngine.
func (s *S3Vectors) DeleteIndex(ctx context.Context, at core.PhysicalIndex) error {
	return s.call(ctx, "DeleteIndex", "vector-index", at, indexOf(at), nil)
}

// PutVectors implements core.VectorEngine.
func (s *S3Vectors) PutVectors(ctx context.Context, at core.PhysicalIndex, vectors []vector.Vector) error {
	in := struct {
		s3vIndex
		Vectors []s3vVector `json:"vectors"`
	}{s3vIndex: indexOf(at), Vectors: make([]s3vVector, len(vectors))}
	for i, v := range vectors {
		in.Vectors[i] = s3vVector{Key: v.Key, Data: &s3vData{Float32: v.Data}}
		if v.Metadata != nil {
			m, err := marshalJSON(v.Metadata)
			if err != nil {
				return fmt.Errorf("backend: encode metadata of %q: %w", v.Key, err)
			}
			in.Vectors[i].Metadata = m
		}
	}
	return s.call(ctx, "PutVectors", "vector", at, in, nil)
}

// GetVectors implements core.VectorEngine.
func (s *S3Vectors) GetVectors(ctx context.Context, at core.PhysicalIndex, keys []string, data, metadata bool) ([]vector.Vector, error) {
	in := struct {
		s3vIndex
		Keys           []string `json:"keys"`
		ReturnData     bool     `json:"returnData"`
		ReturnMetadata bool     `json:"returnMetadata"`
	}{indexOf(at), keys, data, metadata}
	var out struct {
		Vectors []s3vVector `json:"vectors"`
	}
	if err := s.call(ctx, "GetVectors", "vector", at, in, &out); err != nil {
		return nil, err
	}
	return fromS3V(out.Vectors)
}

// ListVectors implements core.VectorEngine. q.After is the service's
// nextToken.
func (s *S3Vectors) ListVectors(ctx context.Context, at core.PhysicalIndex, q core.VectorListQuery) (core.VectorPage, error) {
	in := struct {
		s3vIndex
		MaxResults     int    `json:"maxResults,omitempty"`
		NextToken      string `json:"nextToken,omitempty"`
		SegmentCount   *int   `json:"segmentCount,omitempty"`
		SegmentIndex   *int   `json:"segmentIndex,omitempty"`
		ReturnData     bool   `json:"returnData"`
		ReturnMetadata bool   `json:"returnMetadata"`
	}{indexOf(at), q.Limit, q.After, q.SegmentCount, q.SegmentIndex, q.ReturnData, q.ReturnMetadata}
	var out struct {
		Vectors   []s3vVector `json:"vectors"`
		NextToken string      `json:"nextToken"`
	}
	if err := s.call(ctx, "ListVectors", "vector-index", at, in, &out); err != nil {
		return core.VectorPage{}, err
	}
	vs, err := fromS3V(out.Vectors)
	if err != nil {
		return core.VectorPage{}, err
	}
	return core.VectorPage{Vectors: vs, NextToken: out.NextToken}, nil
}

// QueryVectors implements core.VectorEngine. The filter goes as the
// client sent it.
func (s *S3Vectors) QueryVectors(ctx context.Context, at core.PhysicalIndex, q core.VectorQuery) (core.VectorQueryResult, error) {
	in := struct {
		s3vIndex
		TopK           int             `json:"topK"`
		QueryVector    s3vData         `json:"queryVector"`
		Filter         json.RawMessage `json:"filter,omitempty"`
		NextToken      string          `json:"nextToken,omitempty"`
		ReturnDistance bool            `json:"returnDistance"`
		ReturnMetadata bool            `json:"returnMetadata"`
	}{indexOf(at), q.TopK, s3vData{Float32: q.Vector}, q.RawFilter, q.NextToken, q.ReturnDistance, q.ReturnMetadata}
	var out struct {
		Vectors []struct {
			Key      string          `json:"key"`
			Distance json.Number     `json:"distance"`
			Metadata json.RawMessage `json:"metadata"`
		} `json:"vectors"`
		DistanceMetric vector.DistanceMetric `json:"distanceMetric"`
		NextToken      string                `json:"nextToken"`
	}
	if err := s.call(ctx, "QueryVectors", "vector-index", at, in, &out); err != nil {
		return core.VectorQueryResult{}, err
	}
	res := core.VectorQueryResult{
		Vectors:        make([]core.VectorMatch, len(out.Vectors)),
		DistanceMetric: out.DistanceMetric,
		NextToken:      out.NextToken,
	}
	if res.DistanceMetric == "" {
		res.DistanceMetric = q.Metric
	}
	for i, v := range out.Vectors {
		m, err := decodeMetadata(v.Metadata)
		if err != nil {
			return core.VectorQueryResult{}, err
		}
		res.Vectors[i] = core.VectorMatch{Key: v.Key, Distance: v.Distance, Metadata: m}
	}
	return res, nil
}

// DeleteVectors implements core.VectorEngine.
func (s *S3Vectors) DeleteVectors(ctx context.Context, at core.PhysicalIndex, keys []string) error {
	in := struct {
		s3vIndex
		Keys []string `json:"keys"`
	}{indexOf(at), keys}
	return s.call(ctx, "DeleteVectors", "vector", at, in, nil)
}

func fromS3V(in []s3vVector) ([]vector.Vector, error) {
	out := make([]vector.Vector, len(in))
	for i, v := range in {
		out[i].Key = v.Key
		if v.Data != nil {
			out[i].Data = v.Data.Float32
		}
		m, err := decodeMetadata(v.Metadata)
		if err != nil {
			return nil, err
		}
		out[i].Metadata = m
	}
	return out, nil
}

// decodeMetadata decodes metadata keeping the text of its numbers.
func decodeMetadata(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var m map[string]any
	if err := d.Decode(&m); err != nil {
		return nil, fmt.Errorf("backend: decode S3 Vectors metadata: %w", err)
	}
	return m, nil
}

func marshalJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// call sends operation with body in and decodes the response into out.
func (s *S3Vectors) call(ctx context.Context, operation, resource string, at core.PhysicalIndex, in, out any) error {
	body, err := marshalJSON(in)
	if err != nil {
		return fmt.Errorf("backend: encode %s: %w", operation, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.Endpoint+"/"+operation, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("backend: %s: %w", operation, err)
	}
	req.Header.Set("Content-Type", "application/json")
	creds, err := s.cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return fmt.Errorf("backend: S3 Vectors credentials: %w", err)
	}
	sum := sha256.Sum256(body)
	if err := s.signer.SignHTTP(ctx, creds, req, hex.EncodeToString(sum[:]), "s3vectors", s.cfg.Region, s.cfg.Now()); err != nil {
		return fmt.Errorf("backend: sign %s: %w", operation, err)
	}
	resp, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("backend: %s: %w", operation, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("backend: read %s response: %w", operation, err)
	}
	if resp.StatusCode/100 != 2 {
		return s3vError(operation, resource, at, resp, data)
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("backend: decode %s response: %w", operation, err)
	}
	return nil
}

// S3VectorsError is an error response of S3 Vectors.
type S3VectorsError struct {
	Operation string
	Status    int
	Type      string
	Message   string
}

func (e *S3VectorsError) Error() string {
	return fmt.Sprintf("backend: S3 Vectors %s: %d %s: %s", e.Operation, e.Status, e.Type, e.Message)
}

func s3vError(operation, resource string, at core.PhysicalIndex, resp *http.Response, data []byte) error {
	var body struct {
		Type     string `json:"__type"`
		Code     string `json:"code"`
		Message  string `json:"message"`
		MessageU string `json:"Message"`
	}
	_ = json.Unmarshal(data, &body) // a body that is not JSON has no details
	e := &S3VectorsError{Operation: operation, Status: resp.StatusCode, Message: body.Message}
	if e.Message == "" {
		e.Message = body.MessageU
	}
	for _, t := range []string{resp.Header.Get("X-Amzn-Errortype"), body.Type, body.Code} {
		if t != "" {
			e.Type = t
			break
		}
	}
	// Types may come as "<namespace>#Type" or "Type:<uri>".
	if i := strings.LastIndexByte(e.Type, '#'); i >= 0 {
		e.Type = e.Type[i+1:]
	}
	if i := strings.IndexByte(e.Type, ':'); i >= 0 {
		e.Type = e.Type[:i]
	}
	switch e.Type {
	case "ConflictException":
		return core.Conflict(resource, at.Index).Wrap(e)
	case "AccessDeniedException":
		return core.VectorAccessDenied().Wrap(e)
	case "NotFoundException":
		return core.NotFound(resource, at.Index).Wrap(e)
	case "ValidationException":
		return core.InvalidParameter(resource, e.Message).Wrap(e)
	}
	return e
}
