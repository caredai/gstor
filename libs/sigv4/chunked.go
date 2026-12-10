package sigv4

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strconv"
	"strings"
)

// Streaming algorithms of x-amz-content-sha256.
const (
	StreamingSigned          = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	StreamingSignedTrailer   = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"
	StreamingUnsignedTrailer = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
)

// IsStreaming reports whether x-amz-content-sha256 announces an
// aws-chunked body.
func IsStreaming(contentSHA256 string) bool {
	return strings.HasPrefix(contentSHA256, "STREAMING-AWS4-HMAC-SHA256-PAYLOAD") ||
		strings.HasPrefix(contentSHA256, "STREAMING-UNSIGNED-PAYLOAD")
}

// ChunkOptions configures a ChunkReader.
type ChunkOptions struct {
	// Algorithm is the streaming algorithm of x-amz-content-sha256.
	Algorithm string
	// MaxChunkSize bounds each chunk's payload (8 MiB on the S3 protocol).
	MaxChunkSize int
	// MaxHeaderLength bounds each chunk header line (256 on the S3
	// protocol); 128 when zero.
	MaxHeaderLength int
	// TrailerNames are the trailer headers announced by x-amz-trailer.
	TrailerNames []string
	// Match and Signature verify the chunk signatures of the signed
	// algorithms: the key of the matched secret and the seed signature.
	Match     *Match
	Signature *Signature
}

// ChunkReader decodes an aws-chunked body:
//
//	<hex size>[;chunk-signature=<sig>]\r\n<payload>\r\n ... 0[;chunk-signature=<sig>]\r\n[trailers]\r\n
//
// Read returns the decoded payload. For the signed algorithms each chunk's
// signature is checked, chained from the seed signature, before its bytes
// are returned; a mismatch fails with CodeSignatureDoesNotMatch.
type ChunkReader struct {
	r        *bufio.Reader
	opts     ChunkOptions
	signed   bool
	trailer  bool
	previous string

	buf      []byte
	pending  []byte // verified bytes not yet returned
	done     bool
	err      error
	trailers map[string]string
}

// NewChunkReader returns a reader that decodes and verifies body.
func NewChunkReader(body io.Reader, opts ChunkOptions) (*ChunkReader, error) {
	switch opts.Algorithm {
	case StreamingSigned, StreamingSignedTrailer, StreamingUnsignedTrailer:
	default:
		return nil, newError(CodeInvalidRequest, "Invalid streaming algorithm: %s", opts.Algorithm)
	}
	if opts.MaxHeaderLength == 0 {
		opts.MaxHeaderLength = 128
	}
	c := &ChunkReader{
		r:       bufio.NewReaderSize(body, 64*1024),
		opts:    opts,
		signed:  opts.Algorithm != StreamingUnsignedTrailer,
		trailer: strings.HasSuffix(opts.Algorithm, "-TRAILER"),
	}
	if c.signed {
		if opts.Match == nil || opts.Signature == nil {
			return nil, errors.New("sigv4: signed streaming needs the matched seed signature")
		}
		c.previous = opts.Signature.Signature
	}
	return c, nil
}

// Trailers returns the announced trailer headers, by lowercase name, once
// Read has returned io.EOF.
func (c *ChunkReader) Trailers() map[string]string { return c.trailers }

// Read implements io.Reader.
func (c *ChunkReader) Read(p []byte) (int, error) {
	for len(c.pending) == 0 {
		if c.err != nil {
			return 0, c.err
		}
		if c.done {
			return 0, io.EOF
		}
		c.err = c.next()
	}
	n := copy(p, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

// next reads one whole chunk, verifies it and makes it pending. A chunk is
// buffered entirely (at most MaxChunkSize) because its signature can only
// be checked once all its bytes are read.
func (c *ChunkReader) next() error {
	size, sig, err := c.header()
	if err != nil {
		return err
	}
	if size > c.opts.MaxChunkSize {
		return newError(CodeEntityTooLarge, "Your proposed upload exceeds the maximum allowed chunk size of %d bytes", c.opts.MaxChunkSize)
	}
	if cap(c.buf) < size {
		c.buf = make([]byte, size)
	}
	data := c.buf[:size]
	if _, err := io.ReadFull(c.r, data); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return newError(CodeInvalidRequest, "Unexpected end of chunk data")
		}
		return err
	}
	if size == 0 && c.trailer {
		if err := c.verify(sig, data); err != nil {
			return err
		}
		if err := c.readTrailers(); err != nil {
			return err
		}
		return c.finish()
	}
	if err := c.expectCRLF(); err != nil {
		return err
	}
	if err := c.verify(sig, data); err != nil {
		return err
	}
	if size == 0 {
		return c.finish()
	}
	c.pending = data
	return nil
}

func (c *ChunkReader) finish() error {
	c.done = true
	// Nothing may follow the final chunk.
	if _, err := c.r.Peek(1); err == nil {
		return newError(CodeInvalidRequest, "Unexpected data after final chunk")
	}
	return nil
}

func (c *ChunkReader) header() (int, string, error) {
	line, err := c.readLine(c.opts.MaxHeaderLength, "chunk header")
	if err != nil {
		if errors.Is(err, io.EOF) {
			return 0, "", newError(CodeInvalidRequest, "Missing final chunk")
		}
		return 0, "", err
	}
	sizeHex, sig, signedHeader := strings.Cut(line, ";chunk-signature=")
	if signedHeader {
		if strings.Contains(sig, ";chunk-signature=") || !isHex(sizeHex) || len(sig) != 64 || !isHex(sig) {
			return 0, "", newError(CodeInvalidRequest, "Invalid chunk header")
		}
	} else {
		if !isHex(line) {
			return 0, "", newError(CodeInvalidRequest, "Invalid chunk size")
		}
		if c.signed {
			return 0, "", newError(CodeInvalidSignature, "Missing chunk signature")
		}
	}
	size, err := strconv.ParseUint(sizeHex, 16, 31)
	if err != nil {
		return 0, "", newError(CodeEntityTooLarge, "Your proposed upload exceeds the maximum allowed chunk size of %d bytes", c.opts.MaxChunkSize)
	}
	return int(size), sig, nil
}

// readLine reads a CRLF-terminated line of at most limit bytes. It returns
// io.EOF only when the body ends before the line starts.
func (c *ChunkReader) readLine(limit int, what string) (string, error) {
	var line []byte
	for {
		b, err := c.r.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				if len(line) == 0 {
					return "", io.EOF
				}
				return "", newError(CodeInvalidRequest, "Incomplete %s", what)
			}
			return "", err
		}
		if b == '\n' && len(line) > 0 && line[len(line)-1] == '\r' {
			return string(line[:len(line)-1]), nil
		}
		line = append(line, b)
		if len(line) > limit+1 || (len(line) > limit && line[len(line)-1] != '\r') {
			return "", newError(CodeEntityTooLarge, "Your %s exceeds the maximum allowed size of %d bytes", what, limit)
		}
	}
}

func (c *ChunkReader) expectCRLF() error {
	var crlf [2]byte
	if _, err := io.ReadFull(c.r, crlf[:]); err != nil || crlf != [2]byte{'\r', '\n'} {
		return newError(CodeInvalidRequest, "Missing CRLF after chunk data")
	}
	return nil
}

// readTrailers reads the trailer section after the final chunk header: the
// bytes up to the first CRLF CRLF, which must be present even when no trailer
// follows.
func (c *ChunkReader) readTrailers() error {
	var block []byte
	for !bytes.HasSuffix(block, []byte("\r\n\r\n")) {
		b, err := c.r.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return newError(CodeInvalidRequest, "Incomplete trailer section")
			}
			return err
		}
		block = append(block, b)
		if len(block) > 64*1024 {
			return newError(CodeEntityTooLarge, "Your trailer section exceeds the maximum allowed size")
		}
	}
	parsed := map[string]string{}
	for line := range strings.SplitSeq(string(block[:len(block)-4]), "\r\n") {
		k, v, ok := strings.Cut(line, ":")
		if ok && k != "" {
			parsed[strings.ToLower(k)] = strings.TrimPrefix(v, " ")
		}
	}
	c.trailers = map[string]string{}
	for _, name := range c.opts.TrailerNames {
		key := strings.ToLower(strings.TrimSpace(name))
		if v, ok := parsed[key]; ok {
			c.trailers[key] = v
		}
	}
	return nil
}

func (c *ChunkReader) verify(sig string, data []byte) error {
	if !c.signed {
		return nil
	}
	h := sha256.New()
	h.Write(data)
	chunkHash := hex.EncodeToString(h.Sum(nil))
	want := ChunkSignature(c.opts.Match.SigningKey, c.opts.Signature.LongDate, c.opts.Match.Scope, c.previous, chunkHash)
	if !hmac.Equal([]byte(want), []byte(strings.ToLower(sig))) {
		return newError(CodeSignatureDoesNotMatch, "The request signature we calculated does not match the signature you provided. Check your key and signing method.")
	}
	c.previous = sig
	return nil
}

func isHex(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}
