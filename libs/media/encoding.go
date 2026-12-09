package media

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

// MaxHeaderValueLength is the longest header value accepted where a header is
// stored with an object, such as Content-Encoding.
const MaxHeaderValueLength = 8 << 10

// MaxUserMetadataSize bounds the size of the user metadata of one object.
const MaxUserMetadataSize = 1 << 20

// ErrInvalidContentEncoding is returned by NormalizeContentEncoding.
var ErrInvalidContentEncoding = errors.New("invalid content encoding")

var contentCodings = regexp.MustCompile(
	`^[ \t]*(?:[!#$%&'*+.^_` + "`" + `|~0-9A-Za-z-]+[ \t]*)?(?:,[ \t]*(?:[!#$%&'*+.^_` + "`" + `|~0-9A-Za-z-]+[ \t]*)?)*$`)

// NormalizeContentEncoding validates a Content-Encoding value and returns the
// codings to store with the object. Empty list elements, the transfer framing
// "aws-chunked" and "identity" are removed, because none of them describes a
// stored coding; the rest keep their case and are joined with ", ". It
// returns "" when nothing remains.
func NormalizeContentEncoding(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	if len(value) > MaxHeaderValueLength || !contentCodings.MatchString(value) {
		return "", ErrInvalidContentEncoding
	}
	var codings []string
	for c := range strings.SplitSeq(value, ",") {
		c = strings.Trim(c, " \t")
		if c == "" || strings.EqualFold(c, "aws-chunked") || strings.EqualFold(c, "identity") {
			continue
		}
		codings = append(codings, c)
	}
	return strings.Join(codings, ", "), nil
}

// DecodeUserMetadata decodes user metadata sent base64-encoded in a header
// (x-metadata). It reports false when the value is not base64 of a JSON
// document; such metadata is ignored rather than rejected.
func DecodeUserMetadata(header string) (json.RawMessage, bool) {
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding,
	} {
		b, err := enc.DecodeString(header)
		if err != nil {
			continue
		}
		if !json.Valid(b) {
			return nil, false
		}
		return b, true
	}
	return nil, false
}
