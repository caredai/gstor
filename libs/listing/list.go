package listing

import (
	"strconv"
	"strings"
	"time"
)

// MaxKeys is the largest page size.
const MaxKeys = 1000

// Request holds the options of a listing call.
type Request struct {
	// Prefix restricts the listing; nil when the caller sent none.
	Prefix *string
	// Delimiter folds names into common prefixes; empty for a flat listing.
	Delimiter string
	// Token is the continuation token of the previous page, if any.
	Token string
	// StartAfter starts the first page after this name.
	StartAfter string
	// MaxKeys is the page size; 0 or anything above MaxKeys means MaxKeys.
	MaxKeys int
	// SortColumn and SortOrder are ignored in favor of the token's values.
	SortColumn SortColumn
	SortOrder  SortOrder
	// NoncurrentVersions, DeleteMarkers and ExactMatch are locked by the
	// token: a page must not change them. Empty or nil means unset.
	NoncurrentVersions FilterMode
	DeleteMarkers      FilterMode
	ExactMatch         *bool
	// S3 restricts the token to S3's options.
	S3 bool
}

// Query is a resolved listing request, ready for the database.
type Query struct {
	Prefix    string
	Delimiter string
	// Limit is the page size. The database is asked for Limit+1 rows, so that
	// a further page can be detected.
	Limit int
	// StartAfter is the name to start after: the token's, else the request's.
	StartAfter string
	// Resuming is true when StartAfter comes from a token.
	Resuming           bool
	SortColumn         SortColumn
	SortOrder          SortOrder
	SortColumnAfter    string
	AfterVersion       string
	AfterArchivedAt    string
	NoncurrentVersions FilterMode
	DeleteMarkers      FilterMode
	ExactMatch         bool
}

// MultiRow reports whether one name can yield several rows, so that pages
// resume by version.
func (q Query) MultiRow() bool {
	return q.NoncurrentVersions == Only || q.NoncurrentVersions == Include
}

// Folding reports whether names are folded into common prefixes.
func (q Query) Folding() bool { return q.Delimiter != "" && !q.ExactMatch }

// Resolve decodes the token and combines it with the request.
func Resolve(r Request) (Query, error) {
	q := Query{Delimiter: r.Delimiter, Limit: MaxKeys}
	if r.MaxKeys > 0 && r.MaxKeys < MaxKeys {
		q.Limit = r.MaxKeys
	}
	if r.Prefix != nil {
		q.Prefix = *r.Prefix
	}
	var tok *Token
	if r.Token != "" {
		t, err := DecodeToken(r.Token, r.S3)
		if err != nil {
			return Query{}, err
		}
		tok = &t
	}
	var err error
	if q.NoncurrentVersions, err = locked("noncurrentVersions", tok, func(t *Token) FilterMode { return t.NoncurrentVersions }, r.NoncurrentVersions, Exclude); err != nil {
		return Query{}, err
	}
	if q.DeleteMarkers, err = locked("deleteMarkers", tok, func(t *Token) FilterMode { return t.DeleteMarkers }, r.DeleteMarkers, Exclude); err != nil {
		return Query{}, err
	}
	var exact string
	if r.ExactMatch != nil {
		exact = strconv.FormatBool(*r.ExactMatch)
	}
	exact, err = locked("exactMatch", tok, func(t *Token) string { return strconv.FormatBool(t.ExactMatch) }, exact, "false")
	if err != nil {
		return Query{}, err
	}
	q.ExactMatch = exact == "true"
	if tok == nil {
		q.StartAfter = r.StartAfter
		q.SortColumn, q.SortOrder = r.SortColumn, r.SortOrder
		return q, nil
	}
	if q.ExactMatch && r.Prefix != nil && *r.Prefix != tok.StartAfter {
		return Query{}, &ParameterError{Name: "prefix", Message: `prefix must match the value used to obtain this continuation token (expected "` + tok.StartAfter + `")`}
	}
	q.StartAfter = tok.StartAfter
	if q.StartAfter == "" {
		q.StartAfter = r.StartAfter
	}
	q.Resuming = tok.StartAfter != ""
	q.SortColumn, q.SortOrder = tok.SortColumn, tok.SortOrder
	q.SortColumnAfter, q.AfterVersion, q.AfterArchivedAt = tok.SortColumnAfter, tok.AfterVersion, tok.AfterArchivedAt
	return q, nil
}

// locked returns the token's value of a locked option, rejecting a request
// that sends a different one.
func locked[T ~string](name string, tok *Token, get func(*Token) T, requested, def T) (T, error) {
	if tok == nil {
		if requested == "" {
			return def, nil
		}
		return requested, nil
	}
	stored := get(tok)
	if requested != "" && requested != stored {
		return "", &ParameterError{Name: name, Message: name + ` must match the value used to obtain this continuation token (expected "` + string(stored) + `")`}
	}
	return stored, nil
}

// Row is what a page needs to know of a fetched row.
type Row struct {
	Name string
	// Folder marks a common-prefix row produced by the database.
	Folder     bool
	Version    string
	CreatedAt  time.Time
	UpdatedAt  time.Time
	ArchivedAt *time.Time
}

// Entry is a listed entry: an object row, or a folder. A folder carries the
// timestamps of the row it was folded from.
type Entry[T any] struct {
	// Item is the row; for a folded folder, the first row under it.
	Item T
	// Folder is the folder's name, ending in the delimiter; empty for objects.
	Folder string
}

// Page is a finished listing page.
type Page[T any] struct {
	Folders []Entry[T]
	Objects []Entry[T]
	HasNext bool
	// NextToken continues the listing; empty on the last page.
	NextToken string
	// NextKey is the name of the last entry, for clients that page by name.
	NextKey string
}

// Finish folds and splits the rows fetched for q, at most q.Limit+1 of them,
// into a page.
func Finish[T any](q Query, rows []T, row func(T) Row) Page[T] {
	entries := make([]Entry[T], 0, len(rows))
	prev := ""
	for _, item := range rows {
		r := row(item)
		if r.Folder {
			entries = append(entries, Entry[T]{Item: item, Folder: r.Name})
			continue
		}
		if q.Folding() {
			if prefix, ok := CommonPrefix(r.Name, q.Prefix, q.Delimiter); ok {
				if prefix != prev {
					prev = prefix
					entries = append(entries, Entry[T]{Item: item, Folder: prefix})
				}
				continue
			}
		}
		entries = append(entries, Entry[T]{Item: item})
	}
	var p Page[T]
	p.HasNext = len(entries) > q.Limit
	if p.HasNext {
		entries = entries[:q.Limit]
	}
	for _, e := range entries {
		if e.Folder == "" {
			p.Objects = append(p.Objects, e)
			continue
		}
		if q.Delimiter != "" && !strings.HasSuffix(e.Folder, q.Delimiter) {
			e.Folder += q.Delimiter
		}
		p.Folders = append(p.Folders, e)
	}
	if !p.HasNext {
		return p
	}
	last := entries[len(entries)-1]
	r := row(last.Item)
	// A folded entry resumes after its common prefix, not after its row.
	name := r.Name
	if last.Folder != "" {
		name = last.Folder
	}
	t := Token{
		StartAfter:         name,
		SortOrder:          q.SortOrder,
		SortColumn:         q.SortColumn,
		NoncurrentVersions: q.NoncurrentVersions,
		DeleteMarkers:      q.DeleteMarkers,
		ExactMatch:         q.ExactMatch,
	}
	switch q.SortColumn {
	case SortByCreatedAt:
		t.SortColumnAfter = isoTime(r.CreatedAt)
	case SortByUpdatedAt:
		t.SortColumnAfter = isoTime(r.UpdatedAt)
	}
	if q.MultiRow() {
		t.AfterVersion = r.Version
		t.AfterArchivedAt = "infinity"
		if r.ArchivedAt != nil {
			t.AfterArchivedAt = isoTime(*r.ArchivedAt)
		}
	}
	p.NextToken = t.Encode()
	p.NextKey = name
	return p
}

// CommonPrefix returns the common prefix a name folds into: the name up to
// and including the first delimiter after prefix.
func CommonPrefix(name, prefix, delimiter string) (string, bool) {
	if delimiter == "" || !strings.HasPrefix(name, prefix) {
		return "", false
	}
	i := strings.Index(name[len(prefix):], delimiter)
	if i < 0 {
		return "", false
	}
	return name[:len(prefix)+i+len(delimiter)], true
}

func isoTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}
