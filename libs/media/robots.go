package media

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// ErrInvalidXRobotsTag is returned, wrapped with the reason, by
// CheckXRobotsTag.
var ErrInvalidXRobotsTag = errors.New("invalid X-Robots-Tag")

var (
	simpleRobotsRules     = []string{"all", "noindex", "nofollow", "none", "nosnippet", "indexifembedded", "notranslate", "noimageindex"}
	parametricRobotsRules = []string{"max-snippet", "max-image-preview", "max-video-preview", "unavailable_after"}

	parametricRule      = regexp.MustCompile(`^(` + strings.Join(parametricRobotsRules, "|") + `):\s*(.*)$`)
	parametricRuleStart = regexp.MustCompile(`^(` + strings.Join(parametricRobotsRules, "|") + `):`)
	nextRobotsRule      = regexp.MustCompile(`^,\s*(?:` + strings.Join(simpleRobotsRules, "|") + `|` +
		strings.Join(parametricRobotsRules, "|") + `|[a-zA-Z0-9_-]+:)`)
	decimalInteger = regexp.MustCompile(`^-?\d+$`)
)

func robotsError(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalidXRobotsTag}, args...)...)
}

// CheckXRobotsTag validates an X-Robots-Tag value stored with an object:
//   - a comma-separated list of indexing rules (noindex, max-snippet: 50, …);
//   - optionally scoped to a user agent ("googlebot: noindex").
//
// The error names the first problem it finds.
func CheckXRobotsTag(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return robotsError("X-Robots-Tag header value must be a non-empty string")
	}
	for _, part := range splitRobotsRules(value) {
		if part == "" {
			return robotsError("X-Robots-Tag header contains empty rule")
		}
		if m := parametricRule.FindStringSubmatch(part); m != nil {
			if err := checkParametricRule(m[1], strings.TrimSpace(m[2])); err != nil {
				return err
			}
			continue
		}
		if slices.Contains(simpleRobotsRules, part) {
			continue
		}
		if agent, rules, ok := strings.Cut(part, ":"); ok {
			agent, rules = strings.TrimSpace(agent), strings.TrimSpace(rules)
			if rules == "" {
				return robotsError("X-Robots-Tag user agent %q has no rules specified", agent)
			}
			if err := CheckXRobotsTag(rules); err != nil {
				return err
			}
			continue
		}
		return robotsError("Invalid X-Robots-Tag rule: %q", part)
	}
	return nil
}

// splitRobotsRules splits on commas, except inside an unavailable_after date
// such as "Wed, 03 Dec 2025 13:09:53 GMT", which ends only where another rule
// or a user agent begins.
func splitRobotsRules(value string) []string {
	var parts []string
	rest := value
	for {
		rest = strings.TrimSpace(rest)
		if rest == "" {
			return parts
		}
		if m := parametricRuleStart.FindStringSubmatch(rest); m != nil && m[1] == "unavailable_after" {
			start := len(m[0])
			for start < len(rest) && unicode.IsSpace(rune(rest[start])) {
				start++
			}
			end := -1
			for k := start + 1; k <= len(rest); k++ {
				if k == len(rest) || nextRobotsRule.MatchString(rest[k:]) {
					end = k
					break
				}
			}
			if end < 0 {
				return append(parts, rest)
			}
			parts = append(parts, "unavailable_after: "+strings.TrimSpace(rest[start:end]))
			rest = strings.TrimLeftFunc(strings.TrimPrefix(rest[end:], ","), unicode.IsSpace)
			continue
		}
		part, after, found := strings.Cut(rest, ",")
		parts = append(parts, strings.TrimSpace(part))
		if !found {
			return parts
		}
		rest = after
	}
}

func checkParametricRule(name, value string) error {
	if value == "" {
		return robotsError("X-Robots-Tag rule %q requires a value", name)
	}
	switch name {
	case "max-snippet", "max-video-preview":
		n, err := strconv.ParseInt(value, 10, 64)
		if !decimalInteger.MatchString(value) || err != nil || n < -1 {
			return robotsError("X-Robots-Tag %q value must be an integer >= -1, got: %q", name, value)
		}
	case "max-image-preview":
		if value != "none" && value != "standard" && value != "large" {
			return robotsError("X-Robots-Tag %q value must be one of: none, standard, large, got: %q", name, value)
		}
	case "unavailable_after":
		if !validRobotsDate(value) {
			return robotsError("X-Robots-Tag %q value must be a valid date, got: %q", name, value)
		}
	}
	return nil
}

// robotsDateLayouts are the date forms accepted in unavailable_after. Upstream
// accepts anything JavaScript's Date parser does; these are the forms the
// robots specification and common crawlers use.
var robotsDateLayouts = []string{
	time.RFC1123, time.RFC1123Z, time.RFC850, time.RFC822, time.RFC822Z, time.ANSIC,
	time.RFC3339, time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04:05",
	"2006-01-02", "2 Jan 2006 15:04:05 MST", "2 Jan 2006", "January 2, 2006", "2 January 2006",
}

func validRobotsDate(s string) bool {
	for _, layout := range robotsDateLayouts {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	return false
}
