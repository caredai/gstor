package listing

import (
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ErrInvalidToken reports a continuation token that does not decode.
var ErrInvalidToken = errors.New("invalid continuation token")

// ParameterError reports a listing option that conflicts with the
// continuation token.
type ParameterError struct {
	// Name is the option.
	Name string
	// Message explains the conflict.
	Message string
}

func (e *ParameterError) Error() string { return e.Message }

// FilterMode selects whether noncurrent versions or delete markers are listed.
type FilterMode string

// Filter modes.
const (
	Exclude FilterMode = "exclude"
	Include FilterMode = "include"
	Only    FilterMode = "only"
)

// Valid reports whether m is a known mode.
func (m FilterMode) Valid() bool { return m == Exclude || m == Include || m == Only }

// SortColumn is a column objects can be sorted by.
type SortColumn string

// Sort columns.
const (
	SortByName      SortColumn = "name"
	SortByCreatedAt SortColumn = "created_at"
	SortByUpdatedAt SortColumn = "updated_at"
)

// SortOrder is ascending or descending.
type SortOrder string

// Sort orders.
const (
	Ascending  SortOrder = "asc"
	Descending SortOrder = "desc"
)

// Token is a decoded continuation token. Fields at their defaults are left
// out of the encoding.
type Token struct {
	// StartAfter is the name of the last entry of the previous page.
	StartAfter string
	SortOrder  SortOrder
	SortColumn SortColumn
	// SortColumnAfter is the sort-column value of the last entry, as an ISO
	// timestamp, for non-name sorts.
	SortColumnAfter string
	// AfterVersion and AfterArchivedAt resume within one name's versions.
	// AfterArchivedAt is "infinity" after the current version.
	AfterVersion       string
	AfterArchivedAt    string
	NoncurrentVersions FilterMode
	DeleteMarkers      FilterMode
	ExactMatch         bool
}

// The token encodes each field as a "<key>:<value>" line.
const (
	keyStartAfter      = 'l'
	keySortOrder       = 'o'
	keySortColumn      = 'c'
	keySortColumnAfter = 'a'
	keyAfterVersion    = 'v'
	keyAfterArchivedAt = 'r'
	keyNoncurrent      = 'n'
	keyDeleteMarkers   = 'd'
	keyExactMatch      = 'e'
)

func defaultToken() Token {
	return Token{SortOrder: Ascending, SortColumn: SortByName, NoncurrentVersions: Exclude, DeleteMarkers: Exclude}
}

// Encode returns the token's opaque string form.
func (t Token) Encode() string {
	var b strings.Builder
	add := func(key byte, value string, def string) {
		if value != "" && value != def {
			fmt.Fprintf(&b, "%c:%s\n", key, value)
		}
	}
	add(keyStartAfter, t.StartAfter, "")
	add(keySortOrder, string(t.SortOrder), string(Ascending))
	add(keySortColumn, string(t.SortColumn), string(SortByName))
	add(keySortColumnAfter, t.SortColumnAfter, "")
	add(keyAfterVersion, t.AfterVersion, "")
	add(keyAfterArchivedAt, t.AfterArchivedAt, "")
	add(keyNoncurrent, string(t.NoncurrentVersions), string(Exclude))
	add(keyDeleteMarkers, string(t.DeleteMarkers), string(Exclude))
	if t.ExactMatch {
		add(keyExactMatch, "true", "")
	}
	return base64.StdEncoding.EncodeToString([]byte(strings.TrimSuffix(b.String(), "\n")))
}

var tokenPart = regexp.MustCompile(`^(\S):(.*)$`)

// DecodeToken decodes a token. With s3 set only the start-after field is
// accepted, since the S3 API has no other listing option a token could lock.
// Omitted fields take their defaults.
func DecodeToken(s string, s3 bool) (Token, error) {
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return Token{}, ErrInvalidToken
	}
	t := defaultToken()
	seen := map[byte]bool{}
	for part := range strings.SplitSeq(string(raw), "\n") {
		m := tokenPart.FindStringSubmatch(part)
		if m == nil || len(m[1]) != 1 {
			return Token{}, ErrInvalidToken
		}
		key, value := m[1][0], m[2]
		if seen[key] || (s3 && key != keyStartAfter) {
			return Token{}, ErrInvalidToken
		}
		seen[key] = true
		ok := true
		switch key {
		case keyStartAfter:
			t.StartAfter = value
		case keySortOrder:
			t.SortOrder = SortOrder(value)
			ok = t.SortOrder == Ascending || t.SortOrder == Descending
		case keySortColumn:
			t.SortColumn = SortColumn(value)
			ok = t.SortColumn == SortByName || t.SortColumn == SortByCreatedAt || t.SortColumn == SortByUpdatedAt
		case keySortColumnAfter:
			t.SortColumnAfter = value
		case keyAfterVersion:
			t.AfterVersion = value
		case keyAfterArchivedAt:
			t.AfterArchivedAt = value
		case keyNoncurrent:
			t.NoncurrentVersions = FilterMode(value)
			ok = t.NoncurrentVersions.Valid()
		case keyDeleteMarkers:
			t.DeleteMarkers = FilterMode(value)
			ok = t.DeleteMarkers.Valid()
		case keyExactMatch:
			t.ExactMatch = value == "true"
			ok = value == "true" || value == "false"
		default:
			ok = false
		}
		if !ok {
			return Token{}, ErrInvalidToken
		}
	}
	return t, nil
}

// EncodeBucketToken returns the S3 ListBuckets continuation token that
// resumes after the named bucket.
func EncodeBucketToken(bucket string) string {
	return base64.StdEncoding.EncodeToString([]byte(bucket))
}

// DecodeBucketToken decodes a ListBuckets continuation token. Only tokens
// in the exact form EncodeBucketToken produces are accepted.
func DecodeBucketToken(token string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(token)
	name := string(raw)
	if err != nil || strings.ContainsRune(name, 0) || EncodeBucketToken(name) != token {
		return "", ErrInvalidToken
	}
	return name, nil
}
