package s3xml

import (
	"encoding/xml"
	"strings"
)

// Error is the S3 error document. Unlike other responses it has no
// namespace.
type Error struct {
	XMLName  xml.Name `xml:"Error"`
	Resource string   `xml:"Resource"`
	Code     string   `xml:"Code"`
	Message  string   `xml:"Message"`
	// ServerTime is set for RequestTimeTooSkewed.
	ServerTime *Time `xml:"ServerTime,omitempty"`
}

// ErrorResource returns the resource an error document names: the request
// path without its query and the S3 mount prefix, with empty segments
// dropped.
func ErrorResource(requestURI, prefix string) string {
	path, _, _ := strings.Cut(requestURI, "?")
	path = strings.TrimPrefix(path, prefix)
	var parts []string
	for p := range strings.SplitSeq(path, "/") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, "/")
}
