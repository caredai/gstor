package transform

import (
	"crypto/sha1" //nolint:gosec // a cache key digest, not a security boundary
	"encoding/base64"
	"errors"
	"math"
	"strconv"
	"strings"
)

// Resize modes.
const (
	ResizeCover   = "cover"
	ResizeContain = "contain"
	ResizeFill    = "fill"
)

// Output formats. FormatOrigin keeps the source format and stops the format
// from following the Accept header.
const (
	FormatOrigin = "origin"
	FormatAVIF   = "avif"
	FormatWebP   = "webp"
)

// Gravities. GravitySmart ignores offsets; GravityFocalPoint requires both
// offsets in the 0-1 range.
const (
	GravitySmart      = "sm"
	GravityFocalPoint = "fp"
)

var gravities = []string{"no", "so", "ea", "we", "noea", "nowe", "soea", "sowe", "ce", GravitySmart, GravityFocalPoint} //nolint:misspell // imgproxy gravity names

// Options are the transformations a client asks for. Zero values are unset.
type Options struct {
	Width   int
	Height  int
	Resize  string
	Format  string
	Quality int
	Gravity string
	XOffset *float64
	YOffset *float64
}

// ErrInvalidOptions reports options outside their allowed values.
var ErrInvalidOptions = errors.New("invalid transformation options")

// ErrFocalPoint reports focal-point gravity without valid coordinates.
var ErrFocalPoint = errors.New("Focal point requires x and y coordinates within 0-1 range") //nolint:staticcheck // public message

// Validate checks the options a client sent.
func (o Options) Validate() error {
	bad := func(msg string) error { return errors.Join(ErrInvalidOptions, errors.New(msg)) }
	switch {
	case o.Width < 0:
		return bad("width must be >= 0")
	case o.Height < 0:
		return bad("height must be >= 0")
	case o.Resize != "" && o.Resize != ResizeCover && o.Resize != ResizeContain && o.Resize != ResizeFill:
		return bad("resize must be one of cover, contain, fill")
	case o.Format != "" && o.Format != FormatOrigin && o.Format != FormatAVIF && o.Format != FormatWebP:
		return bad("format must be one of origin, avif, webp")
	case o.Quality != 0 && (o.Quality < 20 || o.Quality > 100):
		return bad("quality must be between 20 and 100")
	case o.Gravity != "" && !contains(gravities, o.Gravity):
		return bad("gravity must be one of " + strings.Join(gravities, ", "))
	case o.XOffset != nil && !finite(*o.XOffset), o.YOffset != nil && !finite(*o.YOffset):
		return bad("offsets must be finite")
	case o.Gravity == GravityFocalPoint && (!unit(o.XOffset) || !unit(o.YOffset)):
		return ErrFocalPoint
	}
	return nil
}

// Limits bounds the output size of a transformation.
type Limits struct {
	// MinSize and MaxSize clamp the width and height.
	MinSize int
	MaxSize int
}

// DefaultLimits are the default size limits.
var DefaultLimits = Limits{MinSize: 1, MaxSize: 2000}

// Segments returns the transformations as imgproxy processing options. With
// keepOriginal set the resize mode is kept in client form, for the
// signed-URL string form.
func (o Options) Segments(limits Limits, keepOriginal bool) ([]string, error) {
	var segments []string
	if o.Height != 0 {
		segments = append(segments, "height:"+strconv.Itoa(clamp(o.Height, limits.MinSize, limits.MaxSize)))
	}
	if o.Width != 0 {
		segments = append(segments, "width:"+strconv.Itoa(clamp(o.Width, limits.MinSize, limits.MaxSize)))
	}
	if o.Width != 0 || o.Height != 0 {
		if keepOriginal {
			segments = append(segments, "resize:"+o.Resize)
		} else {
			segments = append(segments, "resizing_type:"+resizingType(o.Resize))
		}
	}
	if o.Quality != 0 {
		segments = append(segments, "quality:"+strconv.Itoa(o.Quality))
	}
	if o.Format != "" && o.Format != FormatOrigin {
		segments = append(segments, "format:"+o.Format)
	}
	switch o.Gravity {
	case "":
	case GravitySmart:
		segments = append(segments, "gravity:sm")
	case GravityFocalPoint:
		if !unit(o.XOffset) || !unit(o.YOffset) {
			return nil, ErrFocalPoint
		}
		segments = append(segments, "gravity:fp:"+number(*o.XOffset)+":"+number(*o.YOffset))
	default:
		if o.XOffset == nil && o.YOffset == nil {
			segments = append(segments, "gravity:"+o.Gravity)
		} else {
			segments = append(segments, "gravity:"+o.Gravity+":"+number(deref(o.XOffset))+":"+number(deref(o.YOffset)))
		}
	}
	return segments, nil
}

// FollowsAccept reports whether the output format is negotiated from the
// request's Accept header.
func (o Options) FollowsAccept() bool { return o.Format != FormatOrigin }

// LimitSegments returns the processing options that enforce a tenant's
// maximum source resolution, in megapixels.
func LimitSegments(maxResolution *float64) []string {
	if maxResolution == nil {
		return nil
	}
	return []string{"max_src_resolution:" + number(*maxResolution)}
}

// Parse reads the comma-separated string form of the options, as stored in
// signed URLs. Unknown and empty segments are ignored, and numbers are read
// leniently, as JavaScript's parseInt and parseFloat do.
func Parse(s string) Options {
	var o Options
	for param := range strings.SplitSeq(s, ",") {
		parts := strings.Split(param, ":")
		if len(parts) < 2 || parts[1] == "" {
			continue
		}
		name, value := parts[0], parts[1]
		switch name {
		case "height":
			o.Height = parseInt(value)
		case "width":
			o.Width = parseInt(value)
		case "resize":
			o.Resize = value
		case "format":
			o.Format = value
		case "quality":
			o.Quality = parseInt(value)
		case "gravity":
			o.Gravity = value
			if len(parts) > 2 && parts[2] != "" {
				if v, ok := parseFloat(parts[2]); ok {
					o.XOffset = &v
				}
			}
			if len(parts) > 3 && parts[3] != "" {
				if v, ok := parseFloat(parts[3]); ok {
					o.YOffset = &v
				}
			}
		}
	}
	return o
}

// RepresentationETag returns the weak entity-tag of a transformed
// representation: the source entity-tag plus a digest of everything that
// shapes the output. It is empty when the source has no entity-tag.
func RepresentationETag(sourceETag string, variant []string) string {
	unquoted := unquoteETag(sourceETag)
	if unquoted == "" {
		return ""
	}
	sum := sha1.Sum([]byte(strings.Join(variant, "\x00"))) //nolint:gosec // see import
	digest := base64.RawURLEncoding.EncodeToString(sum[:])[:16]
	return `W/"` + unquoted + "-" + digest + `"`
}

// AcceptFormats summarizes the Accept header formats imgproxy negotiates, for
// the representation entity-tag: "o" when the format is fixed, otherwise a
// letter per accepted format.
func AcceptFormats(accept string, followsAccept bool) string {
	if !followsAccept {
		return "o"
	}
	var b strings.Builder
	for _, f := range []struct{ mime, letter string }{{"image/avif", "a"}, {"image/webp", "w"}, {"image/jxl", "j"}} {
		if strings.Contains(accept, f.mime) {
			b.WriteString(f.letter)
		}
	}
	return b.String()
}

// SanitizeAccept drops text/html from an Accept header forwarded to
// imgproxy, so that imgproxy never answers with an HTML error page. It is
// empty when nothing is left.
func SanitizeAccept(accept string) string {
	var kept []string
	for part := range strings.SplitSeq(accept, ",") {
		part = strings.TrimSpace(part)
		if part != "" && !strings.Contains(strings.ToLower(part), "text/html") {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, ",")
}

// Path returns the imgproxy request path that renders the source at
// sourceURL. A local:// source is passed as is; any other is escaped.
func Path(segments, limitSegments []string, sourceURL string) string {
	parts := append([]string{"/public"}, segments...)
	parts = append(parts, limitSegments...)
	if !strings.HasPrefix(sourceURL, "local://") {
		sourceURL = encodeURIComponent(sourceURL)
	}
	parts = append(parts, "plain", sourceURL)
	return strings.Join(parts, "/")
}

func resizingType(resize string) string {
	switch resize {
	case ResizeContain:
		return "fit"
	case ResizeFill:
		return "force"
	default:
		return "fill"
	}
}

func clamp(n, lo, hi int) int { return min(max(n, lo), hi) }

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func finite(f float64) bool { return !math.IsInf(f, 0) && !math.IsNaN(f) }

func unit(f *float64) bool { return f != nil && finite(*f) && *f >= 0 && *f <= 1 }

func deref(f *float64) float64 {
	if f == nil {
		return 0
	}
	return *f
}

// number formats a float the way JavaScript prints it for ordinary values.
func number(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// parseInt reads the leading decimal integer of s, as parseInt(s, 10) does.
// Values that do not start with digits read as 0, the unset value.
func parseInt(s string) int {
	s = strings.TrimLeft(s, " \t\n\r\v\f")
	end := 0
	if end < len(s) && (s[end] == '-' || s[end] == '+') {
		end++
	}
	start := end
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	if end == start {
		return 0
	}
	n, err := strconv.Atoi(s[:end])
	if err != nil {
		return 0
	}
	return n
}

// parseFloat reads the leading decimal number of s, as parseFloat does, and
// reports whether it is finite. "Infinity" reads as not finite.
func parseFloat(s string) (float64, bool) {
	s = strings.TrimLeft(s, " \t\n\r\v\f")
	end := 0
	if end < len(s) && (s[end] == '-' || s[end] == '+') {
		end++
	}
	digits := func() int {
		n := 0
		for end < len(s) && s[end] >= '0' && s[end] <= '9' {
			end++
			n++
		}
		return n
	}
	n := digits()
	if end < len(s) && s[end] == '.' {
		end++
		n += digits()
	}
	if n == 0 {
		return 0, false
	}
	if end < len(s) && (s[end] == 'e' || s[end] == 'E') {
		mark := end
		end++
		if end < len(s) && (s[end] == '-' || s[end] == '+') {
			end++
		}
		if digits() == 0 {
			end = mark
		}
	}
	v, err := strconv.ParseFloat(s[:end], 64)
	return v, err == nil && finite(v)
}

func unquoteETag(value string) string {
	s := strings.TrimPrefix(strings.TrimSpace(value), "W/")
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

// encodeURIComponent escapes everything but A-Z a-z 0-9 - _ . ! ~ * ' ( ).
func encodeURIComponent(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("-_.!~*'()", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&15])
	}
	return b.String()
}
