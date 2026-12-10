package s3

import (
	"bytes"
	"crypto/md5"  //nolint:gosec // Content-MD5 is MD5 by definition.
	"crypto/sha1" //nolint:gosec // x-amz-checksum-sha1 is SHA-1 by definition.
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"io"
	"net/http"
	"strings"

	"github.com/caredai/gstor/libs/core"
)

// checksumHash returns the hash of an x-amz-checksum-* algorithm, named by
// its lowercase header suffix, or nil for an unknown one.
func checksumHash(alg string) hash.Hash {
	switch alg {
	case "crc32":
		return crc32.NewIEEE()
	case "crc32c":
		return crc32.New(crc32.MakeTable(crc32.Castagnoli))
	case "crc64nvme":
		return crc64.New(crc64.MakeTable(crc64NVME))
	case "sha1":
		return sha1.New() //nolint:gosec // see the import.
	case "sha256":
		return sha256.New()
	}
	return nil
}

// crc64NVME is the reversed polynomial of CRC-64/NVME.
const crc64NVME = 0x9a6c9329ac4bc9b5

// digest is one checksum the client sent for the body.
type digest struct {
	header string // the lowercase header or trailer name
	h      hash.Hash
	want   []byte // nil for a trailer, read once the body ends
}

// expectedDigests collects the Content-MD5 and x-amz-checksum-* values of
// the request headers, and the x-amz-checksum-* trailers announced by
// x-amz-trailer. A malformed value fails.
func expectedDigests(hdr http.Header) ([]digest, error) {
	var ds []digest
	if v := hdr.Values("Content-Md5"); len(v) > 0 {
		want, err := base64.StdEncoding.DecodeString(strings.TrimSpace(v[0]))
		if err != nil || len(want) != md5.Size {
			return nil, core.InvalidDigest()
		}
		ds = append(ds, digest{header: "content-md5", h: md5.New(), want: want}) //nolint:gosec // see the import.
	}
	for name, v := range hdr {
		alg, ok := strings.CutPrefix(strings.ToLower(name), "x-amz-checksum-")
		h := checksumHash(alg)
		if !ok || h == nil || len(v) == 0 {
			continue
		}
		want, err := base64.StdEncoding.DecodeString(strings.TrimSpace(v[0]))
		if err != nil || len(want) != h.Size() {
			return nil, core.InvalidRequest("Value for x-amz-checksum-" + alg + " header is invalid.")
		}
		ds = append(ds, digest{header: "x-amz-checksum-" + alg, h: h, want: want})
	}
	for t := range strings.SplitSeq(hdr.Get("X-Amz-Trailer"), ",") {
		t = strings.ToLower(strings.TrimSpace(t))
		alg, ok := strings.CutPrefix(t, "x-amz-checksum-")
		if h := checksumHash(alg); ok && h != nil {
			ds = append(ds, digest{header: t, h: h})
		}
	}
	return ds, nil
}

// verifyingReader hashes a body as it is read and, once it has read size
// bytes (or reached the end when size is unknown), compares every digest:
// the read that ends the body fails on a mismatch, so a backend never
// completes a write of bytes the client did not send.
type verifyingReader struct {
	r        io.Reader
	size     int64 // -1 when unknown
	read     int64
	digests  []digest
	trailers func() map[string]string // nil without a streaming body
	err      error                    // set once the body has ended
}

func (v *verifyingReader) Read(p []byte) (int, error) {
	if v.err != nil {
		return 0, v.err
	}
	if v.size >= 0 && int64(len(p)) > v.size-v.read {
		p = p[:v.size-v.read]
	}
	var n int
	var err error
	if len(p) > 0 {
		n, err = v.r.Read(p)
	}
	for _, d := range v.digests {
		d.h.Write(p[:n])
	}
	v.read += int64(n)
	switch {
	case errors.Is(err, io.EOF):
		v.err = v.finish(false)
	case err != nil:
		return n, err //nolint:wrapcheck // the body's own error, as io.Reader returns it.
	case v.size >= 0 && v.read == v.size:
		v.err = v.finish(true)
	default:
		return n, nil
	}
	return n, v.err
}

// finish checks the digests once the body has ended; drain reads the end of
// a body whose declared length has been read, so a streaming body's
// trailers and its length checks run.
func (v *verifyingReader) finish(drain bool) error {
	if drain {
		var b [1]byte
		k, err := v.r.Read(b[:])
		switch {
		case k > 0:
			return core.EntityTooLarge("body", "its declared length")
		case err != nil && !errors.Is(err, io.EOF):
			return err //nolint:wrapcheck // the body's own error, as io.Reader returns it.
		}
	}
	var trailers map[string]string
	if v.trailers != nil {
		trailers = v.trailers()
	}
	for _, d := range v.digests {
		want := d.want
		if want == nil {
			got, ok := trailers[d.header]
			if !ok {
				return core.InvalidRequest("The request did not send the " + d.header + " trailer it announced.")
			}
			var err error
			if want, err = base64.StdEncoding.DecodeString(strings.TrimSpace(got)); err != nil || len(want) != d.h.Size() {
				return core.InvalidRequest("Value for " + d.header + " trailing header is invalid.")
			}
		}
		if !bytes.Equal(d.h.Sum(nil), want) {
			if d.header == "content-md5" {
				return core.BadDigest("The Content-MD5 you specified did not match what we received.")
			}
			alg := strings.ToUpper(strings.TrimPrefix(d.header, "x-amz-checksum-"))
			return core.BadDigest("The " + alg + " you specified did not match the calculated checksum.")
		}
	}
	return io.EOF
}

// verified wraps body, of size bytes or -1 when unknown, to check the
// request's digests as it is read; trailers returns a streaming body's
// trailers.
func (c *call) verified(body io.Reader, size int64, trailers func() map[string]string) (io.Reader, error) {
	ds, err := expectedDigests(c.r.Header)
	if err != nil || len(ds) == 0 {
		return body, err
	}
	return &verifyingReader{r: body, size: size, digests: ds, trailers: trailers}, nil
}

// readBody reads a small request body of at most limit bytes, checking its
// digests.
func (c *call) readBody(limit int64) ([]byte, error) {
	body, err := c.verified(io.LimitReader(c.r.Body, limit), -1, nil)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	return data, nil
}
