package sigv4

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"testing"
)

func BenchmarkVerifyHeader(b *testing.B) {
	h := http.Header{}
	h.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=host;range;x-amz-content-sha256;x-amz-date,Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41")
	h.Set("Range", "bytes=0-9")
	h.Set("X-Amz-Content-Sha256", EmptySHA256)
	h.Set("X-Amz-Date", "20130524T000000Z")
	req := Request{Method: "GET", Target: "/test.txt", Header: h, Host: "examplebucket.s3.amazonaws.com", Query: url.Values{}}
	v := exampleVerifier()
	b.ReportAllocs()
	for b.Loop() {
		sig, err := ParseAuthorization(h, exampleNow)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := v.Verify(sig, req, exampleNow); err != nil {
			b.Fatal(err)
		}
	}
}

// signedBody encodes size bytes as signed aws-chunked chunks of chunk bytes.
func signedBody(b *testing.B, sig *Signature, m *Match, size, chunk int) []byte {
	b.Helper()
	payload := bytes.Repeat([]byte{'a'}, chunk)
	var body bytes.Buffer
	prev := sig.Signature
	write := func(data []byte) {
		s := ChunkSignature(m.SigningKey, sig.LongDate, m.Scope, prev, hexSHA256(data))
		fmt.Fprintf(&body, "%x;chunk-signature=%s\r\n", len(data), s)
		body.Write(data)
		body.WriteString("\r\n")
		prev = s
	}
	for left := size; left > 0; left -= chunk {
		write(payload[:min(chunk, left)])
	}
	write(nil)
	return body.Bytes()
}

func BenchmarkChunkReaderSigned(b *testing.B) {
	sig, m, _ := streamingExample(b)
	for _, chunk := range []int{64 << 10, 1 << 20} {
		body := signedBody(b, sig, m, 16<<20, chunk)
		b.Run(fmt.Sprintf("chunk=%dKiB", chunk>>10), func(b *testing.B) {
			b.SetBytes(16 << 20)
			b.ReportAllocs()
			for b.Loop() {
				r, err := NewChunkReader(bytes.NewReader(body), ChunkOptions{Algorithm: StreamingSigned, MaxChunkSize: 8 << 20, Match: m, Signature: sig})
				if err != nil {
					b.Fatal(err)
				}
				if _, err := io.Copy(io.Discard, r); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkChunkReaderUnsigned(b *testing.B) {
	payload := bytes.Repeat([]byte{'a'}, 64<<10)
	var body bytes.Buffer
	for range 256 {
		fmt.Fprintf(&body, "%x\r\n", len(payload))
		body.Write(payload)
		body.WriteString("\r\n")
	}
	body.WriteString("0\r\nx-amz-checksum-crc32:AAAAAA==\r\n\r\n")
	b.SetBytes(16 << 20)
	b.ReportAllocs()
	for b.Loop() {
		r, err := NewChunkReader(bytes.NewReader(body.Bytes()), ChunkOptions{
			Algorithm: StreamingUnsignedTrailer, MaxChunkSize: 8 << 20, TrailerNames: []string{"x-amz-checksum-crc32"},
		})
		if err != nil {
			b.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, r); err != nil {
			b.Fatal(err)
		}
	}
}
