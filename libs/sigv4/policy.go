package sigv4

import (
	"encoding/base64"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"
)

// Policy is a decoded POST policy: an expiration and the conditions the
// submitted form must satisfy.
type Policy struct {
	Expiration string            `json:"expiration"`
	Conditions []json.RawMessage `json:"conditions"`
}

// exemptFields need no condition. Every other submitted field, including
// key, bucket and each x-amz-meta-*, must be covered by one, or a holder of
// a signed policy could attach arbitrary fields; fields starting with
// x-ignore- are AWS's documented escape hatch.
var exemptFields = map[string]bool{
	"policy":               true,
	"x-amz-signature":      true,
	"x-amz-algorithm":      true,
	"x-amz-credential":     true,
	"x-amz-date":           true,
	"x-amz-security-token": true,
}

// ParsePolicy decodes a base64 policy document.
func ParsePolicy(encoded string) (*Policy, error) {
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, newError(CodeInvalidSignature, "Invalid POST policy")
	}
	var p Policy
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, newError(CodeInvalidSignature, "Invalid POST policy")
	}
	return &p, nil
}

// CheckExpiration refuses a policy without an expiration or past it. The
// expiration is absolute; no client-supplied date is involved.
func (p *Policy) CheckExpiration(now time.Time) error {
	if p.Expiration == "" {
		return newError(CodeInvalidSignature, "Missing policy expiration")
	}
	exp, err := parseISO8601(p.Expiration)
	if err != nil {
		return newError(CodeInvalidSignature, "Invalid policy expiration")
	}
	if exp.Before(now) {
		return newError(CodeExpiredToken, "The provided token has expired")
	}
	return nil
}

func parseISO8601(s string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.000Z", "2006-01-02T15:04:05Z0700", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, newError(CodeInvalidSignature, "Invalid policy expiration")
}

// CheckConditions evaluates every condition against the submitted fields
// (lowercase names) and refuses a field that no condition covers. bucket,
// taken from the request path, is the value of the bucket field.
func (p *Policy) CheckConditions(submitted map[string]string, bucket string) error {
	if p.Conditions == nil {
		return newError(CodeInvalidSignature, "Invalid policy conditions")
	}
	fields := make(map[string]string, len(submitted)+1)
	for k, v := range submitted {
		fields[k] = v
	}
	if bucket != "" {
		fields["bucket"] = bucket
	}
	covered := map[string]bool{}
	for _, raw := range p.Conditions {
		field, err := evaluateCondition(raw, fields)
		if err != nil {
			return err
		}
		if field != "" {
			covered[field] = true
		}
	}
	for field := range fields {
		if exemptFields[field] || strings.HasPrefix(field, "x-ignore-") {
			continue
		}
		if !covered[field] {
			return newError(CodeAccessDenied, "Policy condition failed: field %q is not covered by the policy", field)
		}
	}
	return nil
}

// ContentLengthRange returns the file size range the policy allows; as on
// S3, the last content-length-range condition applies.
func (p *Policy) ContentLengthRange() (lo, hi int64, ok bool, err error) {
	for _, raw := range p.Conditions {
		var tuple []any
		if json.Unmarshal(raw, &tuple) != nil || len(tuple) == 0 || !isContentLengthRange(tuple[0]) {
			continue
		}
		lo, hi, err = parseContentLengthRange(tuple)
		if err != nil {
			return 0, 0, false, err
		}
		ok = true
	}
	return lo, hi, ok, nil
}

func evaluateCondition(raw json.RawMessage, fields map[string]string) (string, error) {
	var exact map[string]any
	if json.Unmarshal(raw, &exact) == nil && exact != nil {
		if len(exact) != 1 {
			return "", newError(CodeInvalidSignature, "Invalid policy condition")
		}
		for k, v := range exact {
			field := strings.ToLower(k)
			return field, fieldEquals(field, v, fields)
		}
	}
	var tuple []any
	if json.Unmarshal(raw, &tuple) == nil && len(tuple) > 0 {
		if isContentLengthRange(tuple[0]) {
			_, _, err := parseContentLengthRange(tuple)
			return "", err
		}
		op, _ := tuple[0].(string)
		var target string
		if len(tuple) > 1 {
			target, _ = tuple[1].(string)
		}
		if (op == "eq" || op == "starts-with") && target != "" {
			if !strings.HasPrefix(target, "$") {
				return "", newError(CodeInvalidSignature, "Invalid policy condition")
			}
			field := strings.ToLower(target[1:])
			var value any
			if len(tuple) > 2 {
				value = tuple[2]
			}
			if op == "eq" {
				return field, fieldEquals(field, value, fields)
			}
			return field, fieldStartsWith(field, value, fields)
		}
	}
	return "", newError(CodeInvalidSignature, "Unsupported policy condition")
}

func conditionString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

func fieldEquals(field string, expected any, fields map[string]string) error {
	actual, ok := fields[field]
	if !ok || actual != conditionString(expected) {
		return newError(CodeAccessDenied, "Policy condition failed: %q does not match", field)
	}
	return nil
}

func fieldStartsWith(field string, prefix any, fields map[string]string) error {
	actual, ok := fields[field]
	want := conditionString(prefix)
	match := ok
	if ok {
		if field == "content-type" {
			// Each content type of a comma-separated list must match.
			for v := range strings.SplitSeq(strings.TrimRight(actual, ","), ",") {
				if !strings.HasPrefix(strings.TrimSpace(v), want) {
					match = false
				}
			}
		} else {
			match = strings.HasPrefix(actual, want)
		}
	}
	if !match {
		return newError(CodeAccessDenied, "Policy condition failed: %q does not start with %q", field, want)
	}
	return nil
}

func isContentLengthRange(op any) bool {
	s, ok := op.(string)
	return ok && strings.EqualFold(s, "content-length-range")
}

func parseContentLengthRange(tuple []any) (int64, int64, error) {
	invalid := newError(CodeInvalidSignature, "Invalid content-length-range condition")
	if len(tuple) != 3 {
		return 0, 0, invalid
	}
	lo, ok1 := bound(tuple[1])
	hi, ok2 := bound(tuple[2])
	if !ok1 || !ok2 || lo < 0 || lo > hi {
		return 0, 0, invalid
	}
	return lo, hi, nil
}

// bound accepts a safe integer, or a string of digits as S3 does.
func bound(v any) (int64, bool) {
	const maxSafe = 1<<53 - 1
	switch x := v.(type) {
	case float64:
		if x != math.Trunc(x) || math.Abs(x) > maxSafe {
			return 0, false
		}
		return int64(x), true
	case string:
		if x == "" || strings.TrimLeft(x, "0123456789") != "" {
			return 0, false
		}
		n, err := strconv.ParseInt(x, 10, 64)
		return n, err == nil && n <= maxSafe
	}
	return 0, false
}
