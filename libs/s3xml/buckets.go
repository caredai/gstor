package s3xml

import (
	"encoding/xml"
	"strings"
)

// ListAllMyBucketsResult answers ListBuckets.
type ListAllMyBucketsResult struct {
	XMLName           xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListAllMyBucketsResult"`
	Buckets           []Bucket `xml:"Buckets>Bucket"`
	ContinuationToken string   `xml:"ContinuationToken,omitempty"`
	Prefix            *string  `xml:"Prefix,omitempty"`
}

// Bucket is one bucket of ListAllMyBucketsResult.
type Bucket struct {
	Name         string `xml:"Name"`
	CreationDate *Time  `xml:"CreationDate,omitempty"`
}

// LocationConstraint answers GetBucketLocation.
type LocationConstraint struct {
	XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ LocationConstraint"`
	Region  string   `xml:",chardata"`
}

// Versioning statuses as S3 writes them.
const (
	VersioningEnabled   = "Enabled"
	VersioningSuspended = "Suspended"
)

// VersioningConfiguration answers GetBucketVersioning. Status is empty for
// a bucket that never had versioning enabled.
type VersioningConfiguration struct {
	XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ VersioningConfiguration"`
	Status  string   `xml:"Status,omitempty"`
}

// VersioningRequest is the body of PutBucketVersioning.
type VersioningRequest struct {
	Status    []string   `xml:"Status"`
	MfaDelete []string   `xml:"MfaDelete"`
	Other     []anyChild `xml:",any"`
	Text      string     `xml:",chardata"`
}

type anyChild struct {
	XMLName xml.Name
}

// VersioningError says why a PutBucketVersioning body is refused.
type VersioningError int

// Ways a PutBucketVersioning body is refused.
const (
	// VersioningOK accepts the body.
	VersioningOK VersioningError = iota
	// VersioningMalformed answers MalformedXML.
	VersioningMalformed
	// VersioningMfaDelete answers NotSupported: MFA delete.
	VersioningMfaDelete
	// VersioningMissingStatus answers IllegalVersioningConfigurationException.
	VersioningMissingStatus
)

// Check validates the body as S3 does and returns the requested status.
// Status is required and must be Enabled or Suspended; MfaDelete must be
// Enabled or Disabled, and Enabled is not supported; no other element or
// text is allowed.
func (r VersioningRequest) Check() (string, VersioningError) {
	if len(r.Other) > 0 || strings.TrimSpace(r.Text) != "" || len(r.Status) > 1 || len(r.MfaDelete) > 1 {
		return "", VersioningMalformed
	}
	if len(r.MfaDelete) == 1 {
		switch r.MfaDelete[0] {
		case "Disabled":
		case "Enabled":
			return "", VersioningMfaDelete
		default:
			return "", VersioningMalformed
		}
	}
	if len(r.Status) == 0 {
		return "", VersioningMissingStatus
	}
	if s := r.Status[0]; s != VersioningEnabled && s != VersioningSuspended {
		return "", VersioningMalformed
	}
	return r.Status[0], VersioningOK
}
