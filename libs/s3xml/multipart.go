package s3xml

import (
	"encoding/xml"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// InitiateMultipartUploadResult answers CreateMultipartUpload.
type InitiateMultipartUploadResult struct {
	XMLName  xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ InitiateMultipartUploadResult"`
	Bucket   string   `xml:"Bucket"`
	Key      string   `xml:"Key"`
	UploadID string   `xml:"UploadId"`
}

// CompleteMultipartUpload is the body of CompleteMultipartUpload.
type CompleteMultipartUpload struct {
	Parts []CompletedPart `xml:"Part"`
}

// CompletedPart is one part of a CompleteMultipartUpload request.
type CompletedPart struct {
	PartNumber *int    `xml:"PartNumber"`
	ETag       *string `xml:"ETag"`
}

// UnmarshalXML decodes a part, reporting a part number that is not an
// integer as ErrInvalidPart rather than as malformed XML.
func (p *CompletedPart) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	var raw struct {
		PartNumber *string `xml:"PartNumber"`
		ETag       *string `xml:"ETag"`
	}
	if err := d.DecodeElement(&raw, &start); err != nil {
		return err
	}
	p.ETag, p.PartNumber = raw.ETag, nil
	if raw.PartNumber != nil {
		n, err := strconv.Atoi(strings.TrimSpace(*raw.PartNumber))
		if err != nil {
			return fmt.Errorf("%w: PartNumber must be an integer", ErrInvalidPart)
		}
		p.PartNumber = &n
	}
	return nil
}

// MaxPartNumber is the highest part number S3 allows.
const MaxPartNumber = 10000

// ErrInvalidPart reports a part without a valid number or entity-tag.
var ErrInvalidPart = errors.New("invalid part")

// ErrInvalidPartOrder reports parts not in ascending part-number order.
var ErrInvalidPartOrder = errors.New("the list of parts was not in ascending order")

// Check validates the parts: each has a number from 1 to MaxPartNumber and
// an entity-tag, and the numbers ascend strictly.
func (c CompleteMultipartUpload) Check() error {
	prev := 0
	for i, p := range c.Parts {
		if p.PartNumber == nil || p.ETag == nil {
			return fmt.Errorf("%w: Part/%d must have PartNumber and ETag", ErrInvalidPart, i)
		}
		if *p.PartNumber < 1 || *p.PartNumber > MaxPartNumber {
			return fmt.Errorf("%w: Part/%d/PartNumber must be between 1 and %d", ErrInvalidPart, i, MaxPartNumber)
		}
		if *p.PartNumber <= prev {
			return ErrInvalidPartOrder
		}
		prev = *p.PartNumber
	}
	return nil
}

// CompleteMultipartUploadResult answers CompleteMultipartUpload.
type CompleteMultipartUploadResult struct {
	XMLName        xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CompleteMultipartUploadResult"`
	Location       string   `xml:"Location"`
	Bucket         string   `xml:"Bucket"`
	Key            string   `xml:"Key"`
	ChecksumCRC32  string   `xml:"ChecksumCRC32,omitempty"`
	ChecksumCRC32C string   `xml:"ChecksumCRC32C,omitempty"`
	ChecksumSHA1   string   `xml:"ChecksumSHA1,omitempty"`
	ChecksumSHA256 string   `xml:"ChecksumSHA256,omitempty"`
	ETag           string   `xml:"ETag,omitempty"`
}

// CopyPartResult answers UploadPartCopy.
type CopyPartResult struct {
	XMLName      xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CopyPartResult"`
	ETag         string   `xml:"ETag"`
	LastModified *Time    `xml:"LastModified,omitempty"`
}

// ListPartsResult answers ListParts.
type ListPartsResult struct {
	XMLName              xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListPartsResult"`
	Bucket               string   `xml:"Bucket"`
	Key                  string   `xml:"Key"`
	UploadID             string   `xml:"UploadId"`
	PartNumberMarker     *int     `xml:"PartNumberMarker,omitempty"`
	NextPartNumberMarker *int     `xml:"NextPartNumberMarker,omitempty"`
	MaxParts             int      `xml:"MaxParts"`
	IsTruncated          bool     `xml:"IsTruncated"`
	Parts                []Part   `xml:"Part"`
}

// Part is one uploaded part of ListPartsResult.
type Part struct {
	PartNumber   int    `xml:"PartNumber"`
	Size         int64  `xml:"Size"`
	LastModified *Time  `xml:"LastModified,omitempty"`
	ETag         string `xml:"ETag,omitempty"`
}

// ListMultipartUploadsResult answers ListMultipartUploads.
type ListMultipartUploadsResult struct {
	XMLName            xml.Name       `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListMultipartUploadsResult"`
	Bucket             string         `xml:"Bucket"`
	Prefix             string         `xml:"Prefix"`
	KeyMarker          *string        `xml:"KeyMarker,omitempty"`
	UploadIDMarker     *string        `xml:"UploadIdMarker,omitempty"`
	NextKeyMarker      string         `xml:"NextKeyMarker,omitempty"`
	NextUploadIDMarker string         `xml:"NextUploadIdMarker,omitempty"`
	Uploads            []Upload       `xml:"Upload"`
	IsTruncated        bool           `xml:"IsTruncated"`
	MaxUploads         int            `xml:"MaxUploads"`
	Delimiter          *string        `xml:"Delimiter,omitempty"`
	EncodingType       string         `xml:"EncodingType,omitempty"`
	CommonPrefixes     []CommonPrefix `xml:"CommonPrefixes"`
}

// Upload is one in-progress upload of ListMultipartUploadsResult.
type Upload struct {
	Key          string `xml:"Key"`
	Initiated    *Time  `xml:"Initiated,omitempty"`
	UploadID     string `xml:"UploadId"`
	StorageClass string `xml:"StorageClass"`
}
