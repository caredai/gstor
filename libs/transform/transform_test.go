package transform

import (
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
)

func f(v float64) *float64 { return &v }

// source: src/storage/renderer/image.test.ts:192
func TestSegmentsGravity(t *testing.T) {
	tests := []struct {
		opts Options
		want string
	}{
		{Options{Gravity: "no"}, "gravity:no"},
		{Options{Gravity: "so", XOffset: f(0.25), YOffset: f(0.75)}, "gravity:so:0.25:0.75"},
		{Options{Gravity: "ea", XOffset: f(12)}, "gravity:ea:12:0"},
		{Options{Gravity: "we", YOffset: f(12)}, "gravity:we:0:12"},
		{Options{Gravity: "noea", XOffset: f(-12), YOffset: f(4)}, "gravity:noea:-12:4"},
		{Options{Gravity: "nowe", XOffset: f(0), YOffset: f(0)}, "gravity:nowe:0:0"}, //nolint:misspell // imgproxy gravity
		{Options{Gravity: "soea", XOffset: f(0.25), YOffset: f(12)}, "gravity:soea:0.25:12"},
		{Options{Gravity: "sowe", XOffset: f(-0.25), YOffset: f(-0.5)}, "gravity:sowe:-0.25:-0.5"},
		{Options{Gravity: "ce"}, "gravity:ce"},
		// source: src/storage/renderer/image.test.ts:219
		{Options{Gravity: "sm", XOffset: f(12), YOffset: f(-4)}, "gravity:sm"},
		// source: src/storage/renderer/image.test.ts:227
		{Options{Gravity: "fp", XOffset: f(0), YOffset: f(1)}, "gravity:fp:0:1"},
		{Options{Gravity: "fp", XOffset: f(1), YOffset: f(0)}, "gravity:fp:1:0"},
	}
	for _, tt := range tests {
		got, err := tt.opts.Segments(DefaultLimits, false)
		if err != nil || !slices.Equal(got, []string{tt.want}) {
			t.Errorf("Segments(%+v) = %q, %v, want = %q", tt.opts, got, err, tt.want)
		}
	}
	// source: src/storage/renderer/image.test.ts:244
	for _, xy := range [][2]*float64{{nil, f(0.5)}, {f(0.5), nil}, {f(math.NaN()), f(0.5)}, {f(0.5), f(math.Inf(1))}, {f(-0.1), f(0.5)}, {f(0.5), f(1.1)}} {
		o := Options{Gravity: "fp", XOffset: xy[0], YOffset: xy[1]}
		if _, err := o.Segments(DefaultLimits, false); !errors.Is(err, ErrFocalPoint) {
			t.Errorf("Segments(fp %v, %v) = %v, want = ErrFocalPoint", xy[0], xy[1], err)
		}
	}
}

func TestSegments(t *testing.T) {
	tests := []struct {
		opts Options
		keep bool
		want []string
	}{
		{Options{}, false, nil},
		{Options{Width: 100}, false, []string{"width:100", "resizing_type:fill"}},
		{Options{Width: 5000, Height: 0}, false, []string{"width:2000", "resizing_type:fill"}},
		{
			Options{Height: 10, Width: 20, Resize: "contain", Quality: 80, Format: "webp"},
			false,
			[]string{"height:10", "width:20", "resizing_type:fit", "quality:80", "format:webp"},
		},
		{Options{Height: 10, Resize: "fill", Format: "origin"}, false, []string{"height:10", "resizing_type:force"}},
		{Options{Height: 10, Resize: "cover"}, true, []string{"height:10", "resize:cover"}},
		{Options{Height: 10}, true, []string{"height:10", "resize:"}},
		{Options{Height: -5}, false, []string{"height:1", "resizing_type:fill"}},
	}
	for _, tt := range tests {
		got, err := tt.opts.Segments(DefaultLimits, tt.keep)
		if err != nil || !slices.Equal(got, tt.want) {
			t.Errorf("Segments(%+v, %v) = %q, %v, want = %q", tt.opts, tt.keep, got, err, tt.want)
		}
	}
	if got := LimitSegments(f(12.5)); !slices.Equal(got, []string{"max_src_resolution:12.5"}) {
		t.Errorf("LimitSegments = %q", got)
	}
	if got := LimitSegments(nil); got != nil {
		t.Errorf("LimitSegments(nil) = %q", got)
	}
}

// source: src/storage/renderer/image.test.ts:266
func TestParseRoundTrip(t *testing.T) {
	for _, tt := range []struct {
		opts Options
		want string
	}{
		{Options{Gravity: "fp", XOffset: f(0.5), YOffset: f(0.75)}, "gravity:fp:0.5:0.75"},
		{Options{Gravity: "no", XOffset: f(12), YOffset: f(-4)}, "gravity:no:12:-4"},
		{Options{Gravity: "sm", XOffset: f(12), YOffset: f(-4)}, "gravity:sm"},
		{Options{Gravity: "ce"}, "gravity:ce"},
		{Options{Width: 100, Height: 50, Resize: "contain", Quality: 70, Format: "avif"}, "height:50,width:100,resize:contain,quality:70,format:avif"},
	} {
		signed, err := tt.opts.Segments(DefaultLimits, true)
		if err != nil || strings.Join(signed, ",") != tt.want {
			t.Errorf("signed form of %+v = %q, %v, want = %q", tt.opts, signed, err, tt.want)
			continue
		}
		back, err := Parse(tt.want).Segments(DefaultLimits, true)
		if err != nil || strings.Join(back, ",") != tt.want {
			t.Errorf("Parse(%q) round trip = %q, %v", tt.want, back, err)
		}
	}
	// source: src/storage/renderer/image.test.ts:290
	if got, _ := Parse("gravity:no:NaN:Infinity").Segments(DefaultLimits, false); !slices.Equal(got, []string{"gravity:no"}) {
		t.Errorf("non-finite offsets = %q", got)
	}
	// source: src/storage/renderer/image.test.ts:2412
	if got := Parse("width:,height,quality:abc,width:12px,gravity:"); got.Width != 12 || got.Height != 0 || got.Quality != 0 || got.Gravity != "" {
		t.Errorf("malformed segments = %+v", got)
	}
	if got := Parse("gravity:no:1.5e1x:-.5"); *got.XOffset != 15 || *got.YOffset != -0.5 {
		t.Errorf("lenient offsets = %v, %v", *got.XOffset, *got.YOffset)
	}
}

// source: src/http/schemas/transformations.test.ts:14
func TestValidate(t *testing.T) {
	for _, o := range []Options{
		{},
		{Width: 100, Height: 100, Resize: "cover"},
		{Gravity: "sm"},
		{Gravity: "sm", XOffset: f(12), YOffset: f(-4)},
		{Gravity: "ce"},
		{Gravity: "no", XOffset: f(12), YOffset: f(-4)},
		{Gravity: "noea", XOffset: f(0.25), YOffset: f(0.75)},
		{Gravity: "fp", XOffset: f(0), YOffset: f(1)},
		{Gravity: "fp", XOffset: f(0.5), YOffset: f(0.75)},
		{XOffset: f(0.5), YOffset: f(0.5)},
		{Quality: 20},
		{Quality: 100},
		{Format: "origin"},
	} {
		if err := o.Validate(); err != nil {
			t.Errorf("Validate(%+v) = %v", o, err)
		}
	}
	// source: src/http/schemas/transformations.test.ts:29
	for _, o := range []Options{
		{Gravity: "fp"},
		{Gravity: "fp", XOffset: f(0.5)},
		{Gravity: "fp", XOffset: f(1.1), YOffset: f(0.5)},
		{Gravity: "fp", XOffset: f(-0.1), YOffset: f(0.5)},
		{Gravity: "obj"},
		{XOffset: f(math.Inf(1))},
		{Width: -1},
		{Height: -1},
		{Resize: "stretch"},
		{Format: "png"},
		{Quality: 19},
		{Quality: 101},
	} {
		if err := o.Validate(); err == nil {
			t.Errorf("Validate(%+v) succeeded", o)
		}
	}
}

func TestRepresentationETag(t *testing.T) {
	a := RepresentationETag(`"src"`, []string{"width:100", "resizing_type:fill", "w", ""})
	b := RepresentationETag(`W/"src"`, []string{"width:100", "resizing_type:fill", "w", ""})
	c := RepresentationETag(`"src"`, []string{"width:100", "resizing_type:fill", "", ""})
	if a != b || a == c || !strings.HasPrefix(a, `W/"src-`) || len(a) != len(`W/"src-`)+16+1 {
		t.Errorf("RepresentationETag = %q, %q, %q", a, b, c)
	}
	for _, src := range []string{"", `""`, `W/""`} {
		if got := RepresentationETag(src, nil); got != "" {
			t.Errorf("RepresentationETag(%q) = %q, want empty", src, got)
		}
	}
}

// source: src/storage/renderer/image.test.ts:396
func TestAccept(t *testing.T) {
	if got := SanitizeAccept("text/html, image/webp,*/*;q=0.8, TEXT/HTML;q=0.9"); got != "image/webp,*/*;q=0.8" {
		t.Errorf("SanitizeAccept = %q", got)
	}
	// source: src/storage/renderer/image.test.ts:413
	if got := SanitizeAccept("text/html"); got != "" {
		t.Errorf("SanitizeAccept(text/html) = %q", got)
	}
	if got := AcceptFormats("image/avif,image/webp,image/jxl", true); got != "awj" {
		t.Errorf("AcceptFormats = %q", got)
	}
	if got := AcceptFormats("image/webp", false); got != "o" {
		t.Errorf("AcceptFormats(origin) = %q", got)
	}
	if (Options{Format: "origin"}).FollowsAccept() || !(Options{Format: "webp"}).FollowsAccept() {
		t.Error("FollowsAccept")
	}
}

func TestPath(t *testing.T) {
	if got, want := Path(nil, nil, "local:///tmp/cat.png"), "/public/plain/local:///tmp/cat.png"; got != want {
		t.Errorf("Path = %q, want = %q", got, want)
	}
	got := Path([]string{"width:10", "resizing_type:fill"}, []string{"max_src_resolution:5"}, "https://s3.example/b/k?X-Amz-Signature=a+b")
	want := "/public/width:10/resizing_type:fill/max_src_resolution:5/plain/https%3A%2F%2Fs3.example%2Fb%2Fk%3FX-Amz-Signature%3Da%2Bb"
	if got != want {
		t.Errorf("Path = %q, want = %q", got, want)
	}
}

func TestMapError(t *testing.T) {
	tests := []struct {
		status     int
		body       string
		wantStatus int
		wantMsg    string
	}{
		// source: src/storage/renderer/image.test.ts:1758
		{408, "image request timed out", 408, MessageTimedOut},
		{429, "too many image requests", 429, MessageTooManyRequests},
		{500, "Can't download source image: https://internal.example/private.png?X-Amz-Signature=secret", 500, MessageInternal},
		{503, "temporary imgproxy failure", 503, MessageInternal},
		// source: src/storage/renderer/image.test.ts:1815
		{500, "Can't download source image: Image is not compatible with heic/avif", 400, MessageInvalidSourceImage},
		{422, "Can't download source image: Source image resolution is too big", 400, MessageResolutionTooLarge},
		{422, "Can't download source image: Source image frame resolution is too big", 400, MessageFrameResolutionLarge},
		{422, "Can't download source image: Source image file is too big", 400, MessageFileTooLarge},
		{422, "Can't download source image: Source image type not supported", 400, MessageInvalidSourceImage},
		{500, "Can't download source image: invalid TIFF format: image dimensions are not specified", 400, MessageInvalidSourceImage},
		{500, "glib: XML parse error: warning code=100 (3) in (null):8:23: xmlns: URI ns_sfw; is not absolute", 400, MessageInvalidSourceImage},
		{500, "source: bad seek to 3022366\nheif: Invalid input: No 'hvcC' box: No hvcC property in hvc1 type image (2.106)", 400, MessageInvalidSourceImage},
		{422, "Invalid source image \n", 400, MessageInvalidSourceImage},
		{422, "Broken or unsupported image \t", 400, MessageInvalidSourceImage},
		{500, "Can't download source image: invalid JPEG format: missing SOF marker", 400, MessageInvalidSourceImage},
		{500, "Can't download source image: webp: invalid format", 400, MessageInvalidSourceImage},
		{500, "Can't download source image: Invalid ispe data", 400, MessageInvalidSourceImage},
		{500, "Can't download source image: Dimensions data wasn't found in meta box", 400, MessageInvalidSourceImage},
		{422, "VipsJpeg: Invalid JPEG file structure: two SOI markers", 400, MessageInvalidSourceImage},
		{422, "pngload_source: libspng read error\n/vips/vips.go:136", 400, MessageInvalidSourceImage},
		{422, "tiff2vips: unable to read header", 400, MessageInvalidSourceImage},
		{422, "Broken or unsupported SVG image", 400, MessageInvalidSourceImage},
		{422, "SVG syntax error", 400, MessageInvalidSourceImage},
		{422, "Source image format is not supported: psd", 400, MessageInvalidSourceImage},
		{500, "can't download source image: webp: invalid format\n\n/app/imagedata/factory.go:175 github.com/imgproxy/imgproxy/v4/imagedata.(*Factory).DownloadAsync", 400, MessageInvalidSourceImage},
		{422, "Invalid source image\n\n/app/imagetype/errors.go:25 github.com/imgproxy/imgproxy/v4/imagetype.newUnknownFormatError", 400, MessageInvalidSourceImage},
		// source: src/storage/renderer/image.test.ts:1887
		{404, "Can't download source image: https://internal.example/private.png?X-Amz-Signature=secret: 404", 404, MessageSourceImage},
		{422, "Can't download source image: local:///tmp/private-source.jpg: unsupported source state", 422, MessageSourceImage},
		// source: src/storage/renderer/image.test.ts:1905
		{404, "Invalid URL", 404, MessageInvalidTransform},
		{404, "Invalid source \n", 404, MessageInvalidSource},
		{403, "Forbidden", 403, MessageRejected},
		{404, "Not found", 404, MessageNotFound},
		{404, "Source image is unreachable \n", 404, MessageSourceImage},
		{429, "Too many requests \t", 429, MessageTooManyRequests},
		{503, "Timeout", 503, MessageTimedOut},
		{503, "Request was timed out after 20s\n\n/app/server/errors.go:88 github.com/imgproxy/imgproxy/v4/server.newRequestTimeoutError", 503, MessageTimedOut},
		{404, "Source is unreachable\n\n/app/fetcher/errors.go:34 github.com/imgproxy/imgproxy/v4/fetcher.newRequestError", 404, MessageSourceImage},
		{422, "<html>upstream debug</html>", 422, MessageInvalidTransform},
		{502, "<html>upstream failure</html>", 502, MessageInternal},
		{500, "heif: Memory allocation error", 500, MessageInternal},
		{500, "Can't download source image: Invalid meta data from upstream server", 500, MessageInternal},
		{422, "Source response is incomplete", 422, MessageSourceImage},
		{422, "Failed to detect source image type", 422, MessageUndeterminedType},
		{404, "Invalid source URL", 404, MessageInvalidSource},
		// source: src/storage/renderer/image.test.ts:2449
		{400, "", 400, MessageInvalidTransform},
	}
	for _, tt := range tests {
		status, msg := MapError(tt.status, tt.body)
		if status != tt.wantStatus || msg != tt.wantMsg {
			t.Errorf("MapError(%d, %q) = %d, %q, want = %d, %q", tt.status, tt.body, status, msg, tt.wantStatus, tt.wantMsg)
		}
	}
}
