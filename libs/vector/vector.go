package vector

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"unicode/utf8"
)

// Limits of the API.
const (
	// MinDimension and MaxDimension bound the dimension of an index.
	MinDimension = 1
	MaxDimension = 4096
	// MaxQueryTopK bounds topK of QueryVectors.
	MaxQueryTopK = 10_000
	// MaxQueryNextToken bounds the length of a QueryVectors token.
	MaxQueryNextToken = 4_096
	// MaxListResults bounds a page of ListVectors.
	MaxListResults = 1_000
	// DefaultListResults is a page of ListVectors without maxResults.
	DefaultListResults = 500
	// MaxListBuckets bounds a page of ListVectorBuckets and ListIndexes.
	MaxListBuckets = 500
	// MaxSegmentCount bounds the segments of ListVectors.
	MaxSegmentCount = 16
	// MaxPutVectors, MaxGetKeys and MaxDeleteKeys bound a batch.
	MaxPutVectors = 500
	MaxGetKeys    = 100
	MaxDeleteKeys = 500
	// MaxKeyLength bounds a vector key, in code points.
	MaxKeyLength = 1_024
	// MaxFilterableMetadataBytes, MaxMetadataBytes and MaxMetadataKeys
	// bound a vector's metadata, as JSON.
	MaxFilterableMetadataBytes = 2_048
	MaxMetadataBytes           = 40 * 1024
	MaxMetadataKeys            = 50
	// MaxNonFilterableKeys bounds the non-filterable keys of an index, and
	// MaxMetadataKeyLength their length.
	MaxNonFilterableKeys = 10
	MaxMetadataKeyLength = 63
)

// DataType is the element type of an index's vectors.
type DataType string

// The data types.
const DataTypeFloat32 DataType = "float32"

// DistanceMetric is the distance of an index.
type DistanceMetric string

// The distance metrics.
const (
	Cosine    DistanceMetric = "cosine"
	Euclidean DistanceMetric = "euclidean"
)

// Valid reports whether m is a known metric.
func (m DistanceMetric) Valid() bool { return m == Cosine || m == Euclidean }

// Error is a rejected parameter.
type Error struct {
	// Param names the parameter, such as vectors.key.
	Param string
	// Missing is set when the parameter is required and absent.
	Missing bool
	// Message says what is wrong.
	Message string
}

func (e *Error) Error() string { return e.Message }

func invalid(param, format string, args ...any) *Error {
	return &Error{Param: param, Message: fmt.Sprintf(format, args...)}
}

// Missing returns the error of a required parameter that is absent.
func Missing(param string) *Error {
	return &Error{Param: param, Missing: true, Message: "Missing Required Parameter " + param}
}

var (
	bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)
	indexName  = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]{1,61})?[a-z0-9]$`)
)

// MaxIndexNameLength bounds an index name, leaving room for the tenant
// prefix of its physical name within the 63 characters of AWS.
const MaxIndexNameLength = 45

// ValidateBucketName checks a vector bucket name: 3 to 63 lowercase
// letters, digits and hyphens, beginning and ending with a letter or digit.
func ValidateBucketName(name string) error {
	if name == "" {
		return Missing("vectorBucketName")
	}
	if !bucketName.MatchString(name) {
		return invalid("vectorBucketName", "vectorBucketName must be 3 to 63 lowercase letters, digits or hyphens, beginning and ending with a letter or digit")
	}
	return nil
}

// ValidateIndexName checks an index name: 3 to 45 lowercase letters,
// digits, hyphens and dots, beginning and ending with a letter or digit.
func ValidateIndexName(name string) error {
	if name == "" {
		return Missing("indexName")
	}
	if len(name) < 3 || len(name) > MaxIndexNameLength || !indexName.MatchString(name) {
		return invalid("indexName", "indexName must be 3 to %d lowercase letters, digits, hyphens or dots, beginning and ending with a letter or digit", MaxIndexNameLength)
	}
	return nil
}

// IndexConfig is the configuration of an index.
type IndexConfig struct {
	DataType       DataType
	Dimension      int
	DistanceMetric DistanceMetric
	// NonFilterableKeys are metadata keys that QueryVectors filters may
	// not name; their bytes do not count towards the filterable limit.
	NonFilterableKeys []string
}

// Validate checks the configuration; maxDimension is the backend's limit.
func (c IndexConfig) Validate(maxDimension int) error {
	if c.DataType != DataTypeFloat32 {
		return invalid("dataType", "dataType must be float32")
	}
	if c.Dimension < MinDimension || c.Dimension > maxDimension {
		return invalid("dimension", "dimension must be an integer in [%d, %d] for this vector backend, got: %d", MinDimension, maxDimension, c.Dimension)
	}
	if !c.DistanceMetric.Valid() {
		return invalid("distanceMetric", "distanceMetric must be cosine or euclidean")
	}
	if c.NonFilterableKeys != nil {
		if n := len(c.NonFilterableKeys); n < 1 || n > MaxNonFilterableKeys {
			return invalid("metadataConfiguration.nonFilterableMetadataKeys", "nonFilterableMetadataKeys must contain between 1 and %d keys", MaxNonFilterableKeys)
		}
		for i, k := range c.NonFilterableKeys {
			if n := utf8.RuneCountInString(k); n < 1 || n > MaxMetadataKeyLength {
				return invalid("metadataConfiguration.nonFilterableMetadataKeys", "nonFilterableMetadataKeys must be between 1 and %d characters", MaxMetadataKeyLength)
			}
			if slices.Contains(c.NonFilterableKeys[:i], k) {
				return invalid("metadataConfiguration.nonFilterableMetadataKeys", "nonFilterableMetadataKeys must not repeat a key")
			}
		}
	}
	return nil
}

// ValidateKey checks a vector key: 1 to 1024 code points.
func ValidateKey(param, key string) error {
	if n := utf8.RuneCountInString(key); n < 1 || n > MaxKeyLength {
		return invalid(param, "%s must be between 1 and %d characters", param, MaxKeyLength)
	}
	return nil
}

// ValidateKeys checks a batch of 1 to max keys.
func ValidateKeys(keys []string, maxKeys int) error {
	if len(keys) < 1 || len(keys) > maxKeys {
		return invalid("keys", "keys must contain between 1 and %d entries", maxKeys)
	}
	for _, k := range keys {
		if err := ValidateKey("keys", k); err != nil {
			return err
		}
	}
	return nil
}

// Vector is a stored vector.
type Vector struct {
	Key  string
	Data []float32
	// Metadata maps keys to JSON values: strings, booleans, numbers
	// (json.Number) or arrays of those.
	Metadata map[string]any
}

// ValidatePut checks a PutVectors batch against an index.
func ValidatePut(vectors []Vector, cfg IndexConfig) error {
	if len(vectors) < 1 || len(vectors) > MaxPutVectors {
		return invalid("vectors", "vectors must contain between 1 and %d entries", MaxPutVectors)
	}
	seen := make(map[string]bool, len(vectors))
	for _, v := range vectors {
		if v.Key == "" {
			return Missing("vectors.key")
		}
		if err := ValidateKey("vectors.key", v.Key); err != nil {
			return err
		}
		if seen[v.Key] {
			return invalid("vectors", "Request must not contain duplicate keys")
		}
		seen[v.Key] = true
		if len(v.Data) == 0 {
			return Missing("vectors.data.float32")
		}
		if len(v.Data) != cfg.Dimension {
			return invalid("vectors.data.float32", "Invalid record for key '%s': the vector has %d dimensions, the index %d", v.Key, len(v.Data), cfg.Dimension)
		}
		if err := ValidateMetadata(v.Key, v.Metadata, cfg.NonFilterableKeys); err != nil {
			return err
		}
	}
	return nil
}

// ValidateMetadata checks a vector's metadata: values of the allowed
// types, at most 50 keys, 40 KiB in all and 2 KiB without the
// non-filterable keys, measured as JSON.
func ValidateMetadata(key string, m map[string]any, nonFilterable []string) error {
	for k, v := range m {
		if !metadataValue(v) {
			return invalid("vectors.metadata", "Invalid record for key '%s': metadata field %q must be a string, boolean, number or an array of those", key, k)
		}
	}
	if len(m) > MaxMetadataKeys {
		return invalid("vectors.metadata", "Invalid record for key '%s': Metadata must have at most %d keys", key, MaxMetadataKeys)
	}
	if len(m) == 0 {
		return nil
	}
	if n := jsonLen(m); n > MaxMetadataBytes {
		return invalid("vectors.metadata", "Invalid record for key '%s': Total metadata must have at most %d bytes", key, MaxMetadataBytes)
	}
	filterable := m
	if slices.ContainsFunc(nonFilterable, func(k string) bool { _, ok := m[k]; return ok }) {
		filterable = make(map[string]any, len(m))
		for k, v := range m {
			if !slices.Contains(nonFilterable, k) {
				filterable[k] = v
			}
		}
	}
	if n := jsonLen(filterable); n > MaxFilterableMetadataBytes {
		return invalid("vectors.metadata", "Invalid record for key '%s': Filterable metadata must have at most %d bytes", key, MaxFilterableMetadataBytes)
	}
	return nil
}

func primitive(v any) bool {
	switch v.(type) {
	case string, bool, json.Number, float64:
		return true
	}
	return false
}

func metadataValue(v any) bool {
	if a, ok := v.([]any); ok {
		return !slices.ContainsFunc(a, func(e any) bool { return !primitive(e) })
	}
	return primitive(v)
}

// jsonLen is the byte length of v as compact JSON, HTML characters
// unescaped.
func jsonLen(v any) int {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return 0
	}
	return b.Len() - 1
}

// ListSegment checks the segments of ListVectors: both or neither, and
// index below count.
func ListSegment(count, index *int) error {
	if (count == nil) != (index == nil) {
		return invalid("segmentCount", "segmentCount and segmentIndex must be provided together")
	}
	if count == nil {
		return nil
	}
	if *count < 1 || *count > MaxSegmentCount {
		return invalid("segmentCount", "segmentCount must be an integer in [1, %d]", MaxSegmentCount)
	}
	if *index < 0 || *index >= *count {
		return invalid("segmentIndex", "segmentIndex must be less than segmentCount")
	}
	return nil
}
