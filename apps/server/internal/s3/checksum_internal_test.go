package s3

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/caredai/gstor/libs/core"
)

func TestChecksumHashCheckValues(t *testing.T) {
	// The check values of the catalogue of parametrised CRC algorithms.
	for _, tc := range []struct {
		alg  string
		want uint64
	}{{"crc32", 0xcbf43926}, {"crc32c", 0xe3069283}, {"crc64nvme", 0xae8b14860a799888}} {
		h := checksumHash(tc.alg)
		_, _ = io.WriteString(h, "123456789")
		sum := h.Sum(nil)
		var got uint64
		if len(sum) == 4 {
			got = uint64(binary.BigEndian.Uint32(sum))
		} else {
			got = binary.BigEndian.Uint64(sum)
		}
		if got != tc.want {
			t.Errorf("%s: got = %#x, want = %#x", tc.alg, got, tc.want)
		}
	}
}

func TestVerifyingReader(t *testing.T) {
	sum := func(alg, s string) string {
		h := checksumHash(alg)
		_, _ = io.WriteString(h, s)
		return base64.StdEncoding.EncodeToString(h.Sum(nil))
	}
	for _, tc := range []struct {
		name     string
		header   http.Header
		body     string
		size     int64
		trailers map[string]string
		code     core.Code
	}{
		{name: "no digest", header: http.Header{}, body: "abc", size: 3},
		{name: "matching sha256", header: http.Header{"X-Amz-Checksum-Sha256": {sum("sha256", "abc")}}, body: "abc", size: 3},
		{name: "unknown length", header: http.Header{"X-Amz-Checksum-Crc32c": {sum("crc32c", "abc")}}, body: "abc", size: -1},
		{name: "different sha1", header: http.Header{"X-Amz-Checksum-Sha1": {sum("sha1", "abd")}}, body: "abc", size: 3, code: core.CodeBadDigest},
		{name: "body longer than its length", header: http.Header{"X-Amz-Checksum-Crc32": {sum("crc32", "abc")}}, body: "abcd", size: 3, code: core.CodeEntityTooLarge},
		{name: "checksum type is no digest", header: http.Header{"X-Amz-Checksum-Type": {"FULL_OBJECT"}}, body: "abc", size: 3},
		{
			name: "matching trailer", header: http.Header{"X-Amz-Trailer": {"x-amz-checksum-crc32"}}, body: "abc", size: 3,
			trailers: map[string]string{"x-amz-checksum-crc32": sum("crc32", "abc")},
		},
		{name: "missing trailer", header: http.Header{"X-Amz-Trailer": {"x-amz-checksum-crc32"}}, body: "abc", size: 3, trailers: map[string]string{}, code: core.CodeInvalidRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &call{r: &http.Request{Header: tc.header}}
			r, err := c.verified(strings.NewReader(tc.body), tc.size, func() map[string]string { return tc.trailers })
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(r)
			var ce *core.Error
			switch {
			case tc.code == "" && (err != nil || string(got) != tc.body[:len(got)]):
				t.Errorf("got = %q %v, want = the body", got, err)
			case tc.code != "" && (!errors.As(err, &ce) || ce.Code != tc.code):
				t.Errorf("got = %v, want = %s", err, tc.code)
			}
		})
	}
}
