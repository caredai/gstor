package objects

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/media"
	"github.com/caredai/gstor/libs/storage"
)

// maxFormFields bounds the fields before the file of a multipart upload.
const maxFormFields = 10

// parseUpload reads the upload of r into u: a multipart form whose file is
// the body, or a raw body described by headers. A multipart upload's
// fields must precede its file; its size is unknown, since Content-Length
// counts the form framing.
func parseUpload(r *http.Request, u *storage.UploadRequest) error {
	u.XRobotsTag = r.Header.Get("X-Robots-Tag")
	if v := r.Header.Get("Content-Type"); v != "" && !media.ValidMediaType(v) {
		return core.InvalidContentType()
	}
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType == "multipart/form-data" {
		return parseForm(r, u)
	}
	u.Body, u.Size = r.Body, r.ContentLength
	u.ContentType = r.Header.Get("Content-Type")
	u.CacheControl = r.Header.Get("Cache-Control")
	u.ContentEncoding = r.Header.Get("Content-Encoding")
	if v := r.Header.Get("X-Metadata"); v != "" {
		if raw, ok := media.DecodeUserMetadata(v); ok {
			u.UserMetadata = userMetadata(raw)
		}
	}
	return nil
}

func parseForm(r *http.Request, u *storage.UploadRequest) error {
	mr, err := r.MultipartReader()
	if err != nil {
		return core.NoContentProvided().Wrap(err)
	}
	fields := map[string][]string{}
	var file *multipart.Part
	for n := 0; file == nil; n++ {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return core.NoContentProvided()
		}
		if err != nil {
			return core.NoContentProvided().Wrap(err)
		}
		if part.FileName() != "" {
			file = part
			break
		}
		if n >= maxFormFields {
			return core.NoContentProvided()
		}
		v, err := io.ReadAll(io.LimitReader(part, media.MaxUserMetadataSize+1))
		if err != nil {
			return core.NoContentProvided().Wrap(err)
		}
		fields[part.FormName()] = append(fields[part.FormName()], string(v))
	}
	// A second contentEncoding is ambiguous, and a file under that name
	// would become the object body.
	if file.FormName() == "contentEncoding" || len(fields["contentEncoding"]) > 1 {
		return core.InvalidParameter("contentEncoding", "")
	}
	first := func(name string) string {
		if v := fields[name]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	u.Body, u.Size = file, -1
	u.ContentEncoding = first("contentEncoding")
	u.ContentType = first("contentType")
	if u.ContentType == "" {
		u.ContentType = file.Header.Get("Content-Type")
	}
	u.CacheControl = "no-cache"
	if v := first("cacheControl"); v != "" {
		u.CacheControl = "max-age=" + v
	}
	md := first("metadata")
	if _, ok := fields["metadata"]; !ok {
		md = first("userMetadata")
	}
	if md != "" {
		if len(md) > media.MaxUserMetadataSize {
			return core.EntityTooLarge("user_metadata", "")
		}
		u.UserMetadata = userMetadata([]byte(md))
	}
	return nil
}

// userMetadata decodes a JSON object; anything else is ignored.
func userMetadata(raw []byte) map[string]any {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}

// upsert reports whether the x-upsert header allows replacing an object.
func upsert(h http.Header) bool {
	return strings.EqualFold(h.Get("X-Upsert"), "true")
}
