package s3xml

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Namespace is the namespace of S3 response documents other than errors.
const Namespace = "http://s3.amazonaws.com/doc/2006-03-01/"

// Declaration starts every document gstor writes.
const Declaration = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`

// ContentType is the media type of XML responses.
const ContentType = "application/xml; charset=utf-8"

// Marshal encodes a document with the XML declaration.
func Marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(Declaration)
	if err := xml.NewEncoder(&buf).Encode(v); err != nil {
		return nil, fmt.Errorf("encode xml: %w", err)
	}
	return buf.Bytes(), nil
}

// ErrMalformedXML reports a request body that is not a well-formed XML
// document with a single root element.
var ErrMalformedXML = errors.New("invalid XML payload")

// ErrUnexpectedRoot reports a well-formed document with the wrong root
// element.
var ErrUnexpectedRoot = errors.New("unexpected root element")

// MaxDepth is the deepest element nesting Decode accepts.
const MaxDepth = 101

// Decode reads a request document whose root element is named root into v.
// It skips a byte order mark, rejects DOCTYPE declarations, undeclared
// entities, characters XML does not allow and nesting deeper than MaxDepth,
// and allows nothing but comments, processing instructions and whitespace
// around the root element. Element namespaces are not checked, as S3
// clients send them or not. The caller bounds the size of r.
func Decode(r io.Reader, root string, v any) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("read xml: %w", err)
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	name, err := check(data)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMalformedXML, err)
	}
	if name != root {
		return fmt.Errorf("%w: got = %s, want = %s", ErrUnexpectedRoot, name, root)
	}
	d := xml.NewDecoder(bytes.NewReader(data))
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("%w: %w", ErrMalformedXML, err)
	}
	return nil
}

// check scans the whole document and returns the name of its root element.
func check(data []byte) (string, error) {
	if err := checkCharRefs(data); err != nil {
		return "", err
	}
	d := xml.NewDecoder(bytes.NewReader(data))
	d.Strict = true
	var root string
	depth := 0
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			if root == "" {
				return "", errors.New("XML payload must contain a single root element")
			}
			return root, nil
		}
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.Directive:
			return "", errors.New("DOCTYPE is not supported")
		case xml.StartElement:
			if depth == 0 {
				if root != "" {
					return "", errors.New("XML payload must contain a single root element")
				}
				root = t.Name.Local
			}
			depth++
			if depth > MaxDepth {
				return "", fmt.Errorf("XML nesting is deeper than %d", MaxDepth)
			}
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(t)) != 0 {
				return "", errors.New("text outside the root element")
			}
		}
	}
}

var charRef = regexp.MustCompile(`&#(?:x([0-9A-Fa-f]+)|([0-9]+));`)

// checkCharRefs rejects numeric character references to code points XML
// does not allow, such as surrogates, which encoding/xml would replace with
// U+FFFD.
func checkCharRefs(data []byte) error {
	for _, m := range charRef.FindAllSubmatch(data, -1) {
		var n uint64
		var err error
		if m[1] != nil {
			n, err = strconv.ParseUint(string(m[1]), 16, 32)
		} else {
			n, err = strconv.ParseUint(string(m[2]), 10, 32)
		}
		if err != nil || !validCodePoint(n) {
			return errors.New("invalid numeric character reference")
		}
	}
	return nil
}

func validCodePoint(c uint64) bool {
	return c == 0x9 || c == 0xA || c == 0xD || c >= 0x20 && c <= 0xD7FF || c >= 0xE000 && c <= 0xFFFD || c >= 0x10000 && c <= 0x10FFFF
}

// Time is a timestamp written as an ISO 8601 UTC string with milliseconds,
// as JavaScript's toISOString writes it.
type Time time.Time

// MarshalText implements encoding.TextMarshaler.
func (t Time) MarshalText() ([]byte, error) {
	return []byte(time.Time(t).UTC().Format("2006-01-02T15:04:05.000Z")), nil
}

// TimePtr returns a pointer to t as a Time, or nil for the zero time.
func TimePtr(t time.Time) *Time {
	if t.IsZero() {
		return nil
	}
	v := Time(t)
	return &v
}

// EncodingURL is the only list EncodingType S3 defines.
const EncodingURL = "url"

// EncodeKey encodes a key, prefix, delimiter or marker for a list response:
// RFC 3986 percent-encoding when the encoding type is url.
func EncodeKey(value, encodingType string) string {
	if encodingType != EncodingURL {
		return value
	}
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(value); i++ {
		c := value[i]
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&15])
	}
	return b.String()
}

// EncodeKeyPtr is EncodeKey for optional values.
func EncodeKeyPtr(value *string, encodingType string) *string {
	if value == nil {
		return nil
	}
	s := EncodeKey(*value, encodingType)
	return &s
}
