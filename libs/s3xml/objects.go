package s3xml

import "encoding/xml"

// StorageClassStandard is the only storage class gstor reports.
const StorageClassStandard = "STANDARD"

// Object is one entry of a list response.
type Object struct {
	Key          string `xml:"Key"`
	LastModified *Time  `xml:"LastModified,omitempty"`
	ETag         string `xml:"ETag,omitempty"`
	Size         int64  `xml:"Size"`
	StorageClass string `xml:"StorageClass"`
}

// CommonPrefix is a folded prefix of a list response.
type CommonPrefix struct {
	Prefix string `xml:"Prefix"`
}

// ListBucketResultV2 answers ListObjectsV2.
type ListBucketResultV2 struct {
	XMLName               xml.Name       `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
	Name                  string         `xml:"Name"`
	Prefix                string         `xml:"Prefix"`
	ContinuationToken     *string        `xml:"ContinuationToken,omitempty"`
	StartAfter            *string        `xml:"StartAfter,omitempty"`
	Contents              []Object       `xml:"Contents"`
	IsTruncated           bool           `xml:"IsTruncated"`
	MaxKeys               int            `xml:"MaxKeys"`
	Delimiter             *string        `xml:"Delimiter,omitempty"`
	EncodingType          string         `xml:"EncodingType,omitempty"`
	KeyCount              int            `xml:"KeyCount"`
	CommonPrefixes        []CommonPrefix `xml:"CommonPrefixes"`
	NextContinuationToken string         `xml:"NextContinuationToken,omitempty"`
}

// ListBucketResultV1 answers ListObjects.
type ListBucketResultV1 struct {
	XMLName        xml.Name       `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
	Name           string         `xml:"Name"`
	Prefix         string         `xml:"Prefix"`
	Delimiter      *string        `xml:"Delimiter,omitempty"`
	Marker         *string        `xml:"Marker,omitempty"`
	NextMarker     string         `xml:"NextMarker,omitempty"`
	MaxKeys        int            `xml:"MaxKeys"`
	IsTruncated    bool           `xml:"IsTruncated"`
	Contents       []Object       `xml:"Contents"`
	CommonPrefixes []CommonPrefix `xml:"CommonPrefixes"`
	EncodingType   string         `xml:"EncodingType,omitempty"`
}

// CopyObjectResult answers CopyObject.
type CopyObjectResult struct {
	XMLName      xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CopyObjectResult"`
	ETag         string   `xml:"ETag"`
	LastModified *Time    `xml:"LastModified,omitempty"`
}

// GetObjectAttributesResponse answers GetObjectAttributes with the
// attributes asked for.
type GetObjectAttributesResponse struct {
	XMLName      xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ GetObjectAttributesResponse"`
	ETag         *string  `xml:"ETag,omitempty"`
	StorageClass string   `xml:"StorageClass,omitempty"`
	ObjectSize   *int64   `xml:"ObjectSize,omitempty"`
}

// Tagging answers GetObjectTagging; gstor stores no tags, so the set is
// always empty.
type Tagging struct {
	XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ Tagging"`
	TagSet  struct{} `xml:"TagSet"`
}

// Delete is the body of DeleteObjects.
type Delete struct {
	Objects []ObjectIdentifier `xml:"Object"`
	Quiet   bool               `xml:"Quiet"`
}

// ObjectIdentifier names one object of a DeleteObjects request.
type ObjectIdentifier struct {
	Key       *string `xml:"Key"`
	VersionID *string `xml:"VersionId"`
}

// DeleteResult answers DeleteObjects.
type DeleteResult struct {
	XMLName xml.Name        `xml:"http://s3.amazonaws.com/doc/2006-03-01/ DeleteResult"`
	Deleted []DeletedObject `xml:"Deleted"`
	Errors  []DeleteError   `xml:"Error"`
}

// DeletedObject is one deleted key of DeleteResult.
type DeletedObject struct {
	Key string `xml:"Key"`
}

// DeleteError is one key DeleteObjects could not delete.
type DeleteError struct {
	Key     *string `xml:"Key,omitempty"`
	Code    string  `xml:"Code"`
	Message string  `xml:"Message"`
}
