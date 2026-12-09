package delivery

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var httpMonths = map[string]time.Month{
	"Jan": time.January, "Feb": time.February, "Mar": time.March, "Apr": time.April,
	"May": time.May, "Jun": time.June, "Jul": time.July, "Aug": time.August,
	"Sep": time.September, "Oct": time.October, "Nov": time.November, "Dec": time.December,
}

// The three HTTP-date formats of RFC 9110 §5.6.7.
var (
	imfFixdate  = regexp.MustCompile(`^(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun), (\d{2}) (Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) (\d{4}) (\d{2}):(\d{2}):(\d{2}) GMT$`)
	rfc850Date  = regexp.MustCompile(`^(?:Monday|Tuesday|Wednesday|Thursday|Friday|Saturday|Sunday), (\d{2})-(Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)-(\d{2}) (\d{2}):(\d{2}):(\d{2}) GMT$`)
	asctimeDate = regexp.MustCompile(`^(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun) (Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) ( \d|\d{2}) (\d{2}):(\d{2}):(\d{2}) (\d{4})$`)
)

// ParseHTTPDate parses an IMF-fixdate, RFC 850 or asctime HTTP-date. A leap
// second is clamped to 59. A two-digit RFC 850 year more than 50 years ahead
// of now is taken to be in the past century. The result is in UTC.
func ParseHTTPDate(value string, now time.Time) (time.Time, bool) {
	s := strings.TrimSpace(value)
	var year, day, hour, minute, second int
	var month time.Month
	rfc850 := false
	atoi := func(s string) int { n, _ := strconv.Atoi(strings.TrimSpace(s)); return n }
	if m := imfFixdate.FindStringSubmatch(s); m != nil {
		day, month, year = atoi(m[1]), httpMonths[m[2]], atoi(m[3])
		hour, minute, second = atoi(m[4]), atoi(m[5]), atoi(m[6])
	} else if m := rfc850Date.FindStringSubmatch(s); m != nil {
		rfc850 = true
		day, month = atoi(m[1]), httpMonths[m[2]]
		year = now.UTC().Year()/100*100 + atoi(m[3])
		hour, minute, second = atoi(m[4]), atoi(m[5]), atoi(m[6])
	} else if m := asctimeDate.FindStringSubmatch(s); m != nil {
		month, day = httpMonths[m[1]], atoi(m[2])
		hour, minute, second, year = atoi(m[3]), atoi(m[4]), atoi(m[5]), atoi(m[6])
	} else {
		return time.Time{}, false
	}
	if hour > 23 || minute > 59 || second > 60 || year < 100 {
		return time.Time{}, false
	}
	second = min(second, 59)
	at := func(year int) time.Time { return time.Date(year, month, day, hour, minute, second, 0, time.UTC) }
	if rfc850 {
		n := now.UTC()
		fiftyYearsAhead := time.Date(n.Year()+50, n.Month(), n.Day(), n.Hour(), n.Minute(), n.Second(), n.Nanosecond()/1e6*1e6, time.UTC)
		if at(year).After(fiftyYearsAhead) {
			year -= 100
		} else if !at(year + 100).After(fiftyYearsAhead) {
			year += 100
		}
	}
	t := at(year)
	if t.Year() != year || t.Month() != month || t.Day() != day {
		return time.Time{}, false
	}
	return t, true
}

// UnquoteETag strips the weak prefix and the quotes of an entity-tag.
func UnquoteETag(value string) string {
	s := strings.TrimPrefix(strings.TrimSpace(value), "W/")
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' && !strings.ContainsAny(s, "\n\r") {
		return s[1 : len(s)-1]
	}
	return s
}

// Comparison selects how entity-tags are compared (RFC 9110 §8.8.3.2).
type Comparison int

// Comparison functions.
const (
	// Weak comparison ignores the W/ prefix.
	Weak Comparison = iota
	// Strong comparison never matches a weak entity-tag.
	Strong
)

// MatchOptions configures MatchETag.
type MatchOptions struct {
	// NoWildcard makes a bare "*" condition match nothing.
	NoWildcard bool
	// Comparison is the comparison function; Weak by default.
	Comparison Comparison
}

var etagCandidate = regexp.MustCompile(`(?:"[^"]*"|[^,])+`)

// MatchETag reports whether the entity-tag list of an If-Match or
// If-None-Match condition matches eTag. Commas inside quoted entity-tags do
// not separate candidates.
func MatchETag(condition, eTag string, opts MatchOptions) bool {
	if !opts.NoWildcard && strings.TrimSpace(condition) == "*" {
		return true
	}
	strong := opts.Comparison == Strong
	if strong && strings.HasPrefix(strings.TrimSpace(eTag), "W/") {
		return false
	}
	target := UnquoteETag(eTag)
	for _, candidate := range etagCandidate.FindAllString(condition, -1) {
		v := strings.TrimSpace(candidate)
		if v == "" || v == "*" || (strong && strings.HasPrefix(v, "W/")) {
			continue
		}
		if UnquoteETag(v) == target {
			return true
		}
	}
	return false
}

// Preconditions are the conditional headers of a request. A condition whose
// header is absent is nil; dates that do not parse are dropped.
type Preconditions struct {
	IfMatch           *string
	IfNoneMatch       *string
	IfModifiedSince   *time.Time
	IfUnmodifiedSince *time.Time
}

// PreconditionsFrom reads the conditional headers of h. Repeated headers are
// joined with ", ".
func PreconditionsFrom(h http.Header, now time.Time) Preconditions {
	var p Preconditions
	p.IfMatch = joined(h, "If-Match")
	p.IfNoneMatch = joined(h, "If-None-Match")
	p.IfModifiedSince = date(h, "If-Modified-Since", now)
	p.IfUnmodifiedSince = date(h, "If-Unmodified-Since", now)
	return p
}

func joined(h http.Header, name string) *string {
	v := h.Values(name)
	if v == nil {
		return nil
	}
	s := strings.Join(v, ", ")
	return &s
}

func date(h http.Header, name string, now time.Time) *time.Time {
	v := joined(h, name)
	if v == nil {
		return nil
	}
	t, ok := ParseHTTPDate(*v, now)
	if !ok {
		return nil
	}
	return &t
}

// Outcome is the result of evaluating preconditions.
type Outcome int

// Outcomes.
const (
	// Proceed serves the request normally.
	Proceed Outcome = iota
	// NotModified answers 304.
	NotModified
	// PreconditionFailed answers 412.
	PreconditionFailed
)

// unixSeconds truncates a time to HTTP-date precision.
func unixSeconds(t time.Time) int64 { return t.Unix() }

// EvaluateRead evaluates preconditions for a GET or HEAD of a representation
// (RFC 9110 §13.2.2). If-Match uses strong comparison and takes precedence
// over If-Unmodified-Since; If-None-Match uses weak comparison and takes
// precedence over If-Modified-Since. An empty If-None-Match matches nothing
// but still suppresses If-Modified-Since.
func (p Preconditions) EvaluateRead(eTag string, lastModified time.Time) Outcome {
	if p.IfMatch != nil {
		if !MatchETag(*p.IfMatch, eTag, MatchOptions{Comparison: Strong}) {
			return PreconditionFailed
		}
	} else if p.IfUnmodifiedSince != nil && unixSeconds(lastModified) > unixSeconds(*p.IfUnmodifiedSince) {
		return PreconditionFailed
	}
	if p.IfNoneMatch != nil {
		if *p.IfNoneMatch != "" && MatchETag(*p.IfNoneMatch, eTag, MatchOptions{}) {
			return NotModified
		}
	} else if p.IfModifiedSince != nil && unixSeconds(lastModified) <= unixSeconds(*p.IfModifiedSince) {
		return NotModified
	}
	return Proceed
}

// EvaluateCopySource evaluates the x-amz-copy-source-if-* conditions the way
// S3 CopyObject does: every failed condition answers 412.
func (p Preconditions) EvaluateCopySource(eTag string, lastModified time.Time) Outcome {
	failed := false
	if p.IfMatch != nil {
		failed = !MatchETag(*p.IfMatch, eTag, MatchOptions{Comparison: Strong})
	} else if p.IfUnmodifiedSince != nil {
		failed = unixSeconds(lastModified) > unixSeconds(*p.IfUnmodifiedSince)
	}
	if !failed && p.IfNoneMatch != nil {
		failed = MatchETag(*p.IfNoneMatch, eTag, MatchOptions{})
	} else if !failed && p.IfModifiedSince != nil {
		failed = unixSeconds(lastModified) <= unixSeconds(*p.IfModifiedSince)
	}
	if failed {
		return PreconditionFailed
	}
	return Proceed
}
