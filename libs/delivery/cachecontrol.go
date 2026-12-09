package delivery

import "strings"

// SplitCacheControl splits a Cache-Control value into its top-level
// directives. Commas and escaped characters inside quoted-string values do not
// split (RFC 9111 §5.2). Empty elements are dropped.
func SplitCacheControl(value string) []string {
	var directives []string
	var current strings.Builder
	inQuotes := false
	flush := func() {
		if t := strings.TrimSpace(current.String()); t != "" {
			directives = append(directives, t)
		}
		current.Reset()
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case inQuotes && c == '\\' && i+1 < len(value):
			current.WriteByte(c)
			current.WriteByte(value[i+1])
			i++
		case c == '"':
			inQuotes = !inQuotes
			current.WriteByte(c)
		case c == ',' && !inQuotes:
			flush()
		default:
			current.WriteByte(c)
		}
	}
	flush()
	return directives
}

func directiveName(directive string) string {
	name, _, _ := strings.Cut(directive, "=")
	return strings.ToLower(strings.TrimSpace(name))
}

// HasDirective reports whether a Cache-Control value holds the named
// directive, compared case-insensitively.
func HasDirective(value, name string) bool {
	for _, d := range SplitCacheControl(value) {
		if directiveName(d) == name {
			return true
		}
	}
	return false
}

// MergeDirectives appends to base each addition whose directive name is not
// already present in base or in an earlier addition. Empty base entries are
// dropped when anything is merged.
func MergeDirectives(base []string, additions ...string) []string {
	if len(additions) == 0 {
		return base
	}
	var out []string
	names := map[string]bool{}
	for _, b := range base {
		if b == "" {
			continue
		}
		out = append(out, b)
		for _, d := range SplitCacheControl(b) {
			names[directiveName(d)] = true
		}
	}
	for _, a := range additions {
		if n := directiveName(a); !names[n] {
			out = append(out, a)
			names[n] = true
		}
	}
	return out
}

// joinDirectives joins the non-empty values into one header value.
func joinDirectives(values []string) string {
	var parts []string
	for _, v := range values {
		if v != "" {
			parts = append(parts, v)
		}
	}
	return strings.Join(parts, ", ")
}
