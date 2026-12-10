package media

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// ErrInvalidMimeType is returned, wrapped, when a media type is malformed or
// not allowed.
var ErrInvalidMimeType = errors.New("invalid mime type")

// MaxAllowedMimeTypeLength is the longest entry accepted in a bucket's
// allow-list.
const MaxAllowedMimeTypeLength = 1000

// tokenChar reports whether c is an RFC 9110 tchar.
func tokenChar(c byte) bool {
	switch {
	case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		return true
	}
	return strings.IndexByte("!#$%&'*+.^_`|~-", c) >= 0
}

func isWS(c byte) bool { return c == ' ' || c == '\t' }

type scanner struct {
	s string
	i int
}

func (p *scanner) skipWS() {
	for p.i < len(p.s) && isWS(p.s[p.i]) {
		p.i++
	}
}

func (p *scanner) token() string {
	start := p.i
	for p.i < len(p.s) && tokenChar(p.s[p.i]) {
		p.i++
	}
	return p.s[start:p.i]
}

// unit returns the code point at the cursor and its length in bytes. A byte
// that is not valid UTF-8 counts as the Latin-1 character of the same value,
// which is how HTTP header bytes outside ASCII are read (obs-text).
func (p *scanner) unit() (rune, int) {
	r, n := utf8.DecodeRuneInString(p.s[p.i:])
	if r == utf8.RuneError && n == 1 {
		return rune(p.s[p.i]), 1
	}
	return r, n
}

// qdText reports whether r may appear unescaped in a quoted string.
func qdText(r rune) bool {
	return r == '\t' || r == ' ' || r == 0x21 || (r >= 0x23 && r <= 0x5b) ||
		(r >= 0x5d && r <= 0x7e) || (r >= 0x80 && r <= 0xff)
}

// quotedPair reports whether r may follow a backslash in a quoted string.
func quotedPair(r rune) bool {
	return r == '\t' || (r >= 0x20 && r <= 0x7e) || (r >= 0x80 && r <= 0xff)
}

// quoted consumes an RFC 9110 quoted-string and reports whether one was
// there. On failure the cursor is left unchanged.
func (p *scanner) quoted() bool {
	if p.i >= len(p.s) || p.s[p.i] != '"' {
		return false
	}
	j := p.i + 1
	for j < len(p.s) {
		q := scanner{s: p.s, i: j}
		r, n := q.unit()
		switch {
		case r == '"':
			p.i = j + 1
			return true
		case r == '\\':
			if j+1 >= len(p.s) {
				return false
			}
			q.i = j + 1
			r2, n2 := q.unit()
			if !quotedPair(r2) {
				return false
			}
			j += 1 + n2
		case qdText(r):
			j += n
		default:
			return false
		}
	}
	return false
}

// parameter consumes `;` [WS] [token "=" (token | quoted-string) [WS]].
func (p *scanner) parameter() bool {
	if p.i >= len(p.s) || p.s[p.i] != ';' {
		return false
	}
	p.i++
	p.skipWS()
	save := p.i
	if p.token() == "" || p.i >= len(p.s) || p.s[p.i] != '=' {
		p.i = save
		return true
	}
	p.i++
	if p.token() == "" && !p.quoted() {
		p.i = save
		return true
	}
	p.skipWS()
	return true
}

// parseMediaType parses a Content-Type value and returns its lowercased
// type/subtype, without parameters. allowWildcard accepts a subtype of
// exactly "*" (as in "image/*").
func parseMediaType(s string, allowWildcard bool) (string, bool) {
	p := scanner{s: s}
	p.skipWS()
	typ := p.token()
	if typ == "" || p.i >= len(s) || s[p.i] != '/' {
		return "", false
	}
	p.i++
	sub := p.token()
	if sub == "" {
		return "", false
	}
	typ, sub = strings.ToLower(typ), strings.ToLower(sub)
	if strings.Contains(typ, "*") || (strings.Contains(sub, "*") && (!allowWildcard || sub != "*")) {
		return "", false
	}
	p.skipWS()
	for p.i < len(s) {
		if !p.parameter() {
			return "", false
		}
	}
	return typ + "/" + sub, true
}

// ValidMediaType reports whether s is a well-formed Content-Type value: a
// type/subtype of tokens with optional parameters (RFC 9110 section 8.3.1).
func ValidMediaType(s string) bool {
	_, ok := parseMediaType(s, false)
	return ok
}

// NormalizeAllowedMimeTypes validates a bucket's allow-list and reduces each
// entry to the lowercased type/subtype that uploads are compared with,
// dropping duplicates. Entries may use a "*" subtype.
func NormalizeAllowedMimeTypes(types []string) ([]string, error) {
	out := make([]string, 0, len(types))
	seen := make(map[string]bool, len(types))
	for _, t := range types {
		var (
			mt string
			ok bool
		)
		if len(t) <= MaxAllowedMimeTypeLength {
			mt, ok = parseMediaType(t, true)
		}
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrInvalidMimeType, t)
		}
		if !seen[mt] {
			seen[mt] = true
			out = append(out, mt)
		}
	}
	return out, nil
}

// CheckMimeType returns an error wrapping ErrInvalidMimeType unless mimeType
// is well formed and matched by an entry of allowed, exactly or by its
// "type/*" wildcard. Malformed entries in allowed match nothing.
func CheckMimeType(mimeType string, allowed []string) error {
	requested, ok := parseMediaType(mimeType, false)
	if !ok {
		return fmt.Errorf("%w: %q", ErrInvalidMimeType, mimeType)
	}
	wildcard := requested[:strings.IndexByte(requested, '/')+1] + "*"
	for _, a := range allowed {
		if a == requested || a == wildcard {
			return nil
		}
		if mt, ok := parseMediaType(a, true); ok && (mt == requested || mt == wildcard) {
			return nil
		}
	}
	return fmt.Errorf("%w: %q", ErrInvalidMimeType, mimeType)
}
