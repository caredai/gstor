package delivery

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
)

// ErrInvalidRange reports a Range or copy-source range that cannot be
// satisfied. Downloads answer it with 416; copies with 400.
var ErrInvalidRange = errors.New("invalid range provided")

// maxSafeInteger is the largest integer a JavaScript number holds exactly;
// upstream rejects larger offsets.
const maxSafeInteger = 1<<53 - 1

// ByteRange is an inclusive byte range of an object.
type ByteRange struct {
	// Start is the first byte.
	Start int64
	// End is the last byte.
	End int64
}

// Length returns the number of bytes in the range.
func (r ByteRange) Length() int64 { return r.End - r.Start + 1 }

// ContentRange returns the Content-Range value for the range of an object of
// the given total size.
func (r ByteRange) ContentRange(total int64) string {
	return fmt.Sprintf("bytes %d-%d/%d", r.Start, r.End, total)
}

var (
	rangePattern     = regexp.MustCompile(`(?i)^bytes=(\d*)-(\d*)$`)
	copyRangePattern = regexp.MustCompile(`^bytes=(\d+)-(\d+)$`)
)

// ParseRange parses a single-range Range header against an object of the
// given size. An end past the object is clamped; a suffix range longer than
// the object covers it whole.
func ParseRange(header string, size int64) (ByteRange, error) {
	m := rangePattern.FindStringSubmatch(header)
	if m == nil || size <= 0 || (m[1] == "" && m[2] == "") {
		return ByteRange{}, ErrInvalidRange
	}
	if m[1] == "" {
		suffix, ok := safeInt(m[2])
		if !ok || suffix <= 0 {
			return ByteRange{}, ErrInvalidRange
		}
		return ByteRange{Start: max(size-suffix, 0), End: size - 1}, nil
	}
	start, ok := safeInt(m[1])
	end := size - 1
	if m[2] != "" {
		var endOK bool
		end, endOK = safeInt(m[2])
		ok = ok && endOK
	}
	if !ok || !validRange(start, end, size) {
		return ByteRange{}, ErrInvalidRange
	}
	return ByteRange{Start: start, End: min(end, size-1)}, nil
}

// ParseCopySourceRange parses x-amz-copy-source-range, which must name both
// ends inside the source object.
func ParseCopySourceRange(header string, size int64) (ByteRange, error) {
	m := copyRangePattern.FindStringSubmatch(header)
	if m == nil {
		return ByteRange{}, ErrInvalidRange
	}
	start, ok1 := safeInt(m[1])
	end, ok2 := safeInt(m[2])
	if !ok1 || !ok2 || !validRange(start, end, size) || end >= size {
		return ByteRange{}, ErrInvalidRange
	}
	return ByteRange{Start: start, End: end}, nil
}

func validRange(start, end, size int64) bool {
	return start >= 0 && end >= start && start < size
}

func safeInt(s string) (int64, bool) {
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n <= maxSafeInteger
}
