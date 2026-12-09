package transform

import (
	"regexp"
	"strings"
)

// Public messages for imgproxy failures.
const (
	MessageInternal             = "Internal error"
	MessageSourceImage          = "Unable to download source image"
	MessageInvalidTransform     = "Invalid image request"
	MessageInvalidSource        = "Invalid image source"
	MessageRejected             = "Image transformation request was rejected"
	MessageNotFound             = "Not found"
	MessageTooManyRequests      = "Too many requests"
	MessageTimedOut             = "Image request timed out"
	MessageInvalidSourceImage   = "The source image is invalid or unsupported for rendering"
	MessageUndeterminedType     = "Unable to determine source image type"
	MessageResolutionTooLarge   = "The source image resolution is too large to process"
	MessageFrameResolutionLarge = "The source image frame resolution is too large to process"
	MessageFileTooLarge         = "The source image file is too large to process"
	MessageContentEncoded       = "Cannot transform a content-encoded object"
)

type pattern struct {
	re      *regexp.Regexp
	message string
}

// sourceImageErrors are failures of the source image itself; they answer
// 400 whatever imgproxy's status.
var sourceImageErrors = []pattern{
	{regexp.MustCompile(`(?i)Image is not compatible with\b`), MessageInvalidSourceImage},
	{regexp.MustCompile(`(?i)Source image (?:type|format) (?:is )?not supported`), MessageInvalidSourceImage},
	{regexp.MustCompile(`(?i)invalid TIFF format:`), MessageInvalidSourceImage},
	{regexp.MustCompile(`(?i)^Can't download source image: invalid JPEG format:`), MessageInvalidSourceImage},
	{regexp.MustCompile(`(?i)^Can't download source image: webp: invalid format$`), MessageInvalidSourceImage},
	{regexp.MustCompile(`(?i)^Can't download source image: (?:Invalid (?:box data size|(?:ftyp|meta|ispe) data)|Dimensions data wasn't found in meta box)$`), MessageInvalidSourceImage},
	{regexp.MustCompile(`(?i)^(?:\S+load_(?:buffer|source)|\S+2vips|VipsJpeg): `), MessageInvalidSourceImage},
	{regexp.MustCompile(`(?i)XML parse error:`), MessageInvalidSourceImage},
	{regexp.MustCompile(`(?i)heif: Invalid input:`), MessageInvalidSourceImage},
	{regexp.MustCompile(`(?i)^Invalid source image$`), MessageInvalidSourceImage},
	{regexp.MustCompile(`(?i)^Broken or unsupported (?:SVG )?image$`), MessageInvalidSourceImage},
	{regexp.MustCompile(`(?i)^SVG syntax error$`), MessageInvalidSourceImage},
	{regexp.MustCompile(`(?i)Source image resolution is too big`), MessageResolutionTooLarge},
	{regexp.MustCompile(`(?i)Source image frame resolution is too big`), MessageFrameResolutionLarge},
	{regexp.MustCompile(`(?i)Source image file is too big`), MessageFileTooLarge},
}

// publicErrors keep imgproxy's status with a fixed message.
var publicErrors = []pattern{
	{regexp.MustCompile(`(?i)^Source (?:image )?is unreachable$`), MessageSourceImage},
	{regexp.MustCompile(`(?i)^Source response is incomplete$`), MessageSourceImage},
	{regexp.MustCompile(`(?i)^Invalid URL$`), MessageInvalidTransform},
	{regexp.MustCompile(`(?i)^Invalid source(?: URL)?$`), MessageInvalidSource},
	{regexp.MustCompile(`(?i)^Failed to detect source image type$`), MessageUndeterminedType},
	{regexp.MustCompile(`(?i)^Forbidden$`), MessageRejected},
	{regexp.MustCompile(`(?i)^Not found$`), MessageNotFound},
	{regexp.MustCompile(`(?i)^Too many requests$`), MessageTooManyRequests},
	{regexp.MustCompile(`(?i)^(?:Timeout|Request was timed out\b.*)$`), MessageTimedOut},
}

var (
	sourceImagePattern = regexp.MustCompile(`(?i)Can't download source image\b`)
	stackTrace         = regexp.MustCompile(`\r?\n\r?\n\S+\.go:\d+\s`)
)

// MapError maps an imgproxy error response to the status and public message
// to answer with. imgproxy's own message is never shown, since it can hold
// internal URLs.
func MapError(status int, body string) (int, string) {
	message := normalizeMessage(body)
	if message == "" {
		message = "Request failed"
	}
	for _, p := range sourceImageErrors {
		if p.re.MatchString(message) {
			return 400, p.message
		}
	}
	switch status {
	case 408:
		return status, MessageTimedOut
	case 429:
		return status, MessageTooManyRequests
	}
	for _, p := range publicErrors {
		if p.re.MatchString(message) {
			return status, p.message
		}
	}
	switch {
	case status >= 500:
		return status, MessageInternal
	case sourceImagePattern.MatchString(message):
		return status, MessageSourceImage
	}
	return status, MessageInvalidTransform
}

// normalizeMessage drops a Go stack trace that imgproxy's development mode
// appends after a blank line, and trims the rest.
func normalizeMessage(body string) string {
	if loc := stackTrace.FindStringIndex(body); loc != nil {
		body = body[:loc[0]]
	}
	return strings.TrimSpace(body)
}
