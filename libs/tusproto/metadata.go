package tusproto

import (
	"encoding/base64"
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

// Upload metadata keys gstor reads.
const (
	MetaBucketName      = "bucketName"
	MetaObjectName      = "objectName"
	MetaContentType     = "contentType"
	MetaCacheControl    = "cacheControl"
	MetaContentEncoding = "contentEncoding"
	MetaMetadata        = "metadata"
)

// Metadata is decoded Upload-Metadata. A key sent without a value maps to
// the empty string.
type Metadata map[string]string

// ParseMetadata decodes an Upload-Metadata header. It fails with
// ErrInvalidMetadata on an empty header, a key that is empty, non-ASCII or
// repeated, or a value that is not padded standard base64.
func ParseMetadata(header string) (Metadata, error) {
	if strings.TrimSpace(header) == "" {
		return nil, ErrInvalidMetadata
	}
	meta := Metadata{}
	for pair := range strings.SplitSeq(header, ",") {
		tokens := strings.Split(pair, " ")
		if len(tokens) > 2 || !validKey(tokens[0]) {
			return nil, ErrInvalidMetadata
		}
		if _, dup := meta[tokens[0]]; dup {
			return nil, ErrInvalidMetadata
		}
		value := ""
		if len(tokens) == 2 {
			if len(tokens[1])%4 != 0 {
				return nil, ErrInvalidMetadata
			}
			b, err := base64.StdEncoding.Strict().DecodeString(tokens[1])
			if err != nil {
				return nil, ErrInvalidMetadata
			}
			value = strings.ToValidUTF8(string(b), "�")
		}
		meta[tokens[0]] = value
	}
	return meta, nil
}

// String encodes the metadata as an Upload-Metadata header, in key order.
func (m Metadata) String() string {
	pairs := make([]string, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if m[k] == "" {
			pairs = append(pairs, k)
			continue
		}
		pairs = append(pairs, k+" "+base64.StdEncoding.EncodeToString([]byte(m[k])))
	}
	return strings.Join(pairs, ",")
}

// UserMetadata decodes the JSON object in the metadata key. It is nil when
// the key is absent or does not hold a JSON object; upstream
// ignores such values rather than failing the upload.
func (m Metadata) UserMetadata() map[string]any {
	raw := m[MetaMetadata]
	if raw == "" {
		return nil
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return nil
	}
	return v
}

func validKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] > 127 || key[i] == ' ' || key[i] == ',' {
			return false
		}
	}
	return true
}
