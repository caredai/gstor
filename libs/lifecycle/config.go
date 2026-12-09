package lifecycle

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
)

// Limits of a lifecycle configuration.
const (
	// MaxRules is the largest number of rules in one configuration.
	MaxRules = 1000
	// MaxNoncurrentDays is the largest NoncurrentDays value.
	MaxNoncurrentDays = 2147483647
	// MaxNewerNoncurrentVersions is the largest NewerNoncurrentVersions value.
	MaxNewerNoncurrentVersions = 100
	// MaxRuleIDLength is the longest rule ID, in UTF-16 code units as S3 counts.
	MaxRuleIDLength = 255
)

// Status says whether a rule is applied.
type Status string

// Rule statuses.
const (
	StatusEnabled  Status = "Enabled"
	StatusDisabled Status = "Disabled"
)

// Rule is a normalized lifecycle rule. Every rule has an ID: one the caller
// gave, or one derived from the rule's content. The filter is always the whole
// bucket.
type Rule struct {
	ID     string
	Status Status
	// NoncurrentDays is how many days a version stays after it became
	// noncurrent, from 1 to MaxNoncurrentDays.
	NoncurrentDays int64
	// NewerNoncurrentVersions is how many newer noncurrent versions are kept
	// regardless of age, from 1 to MaxNewerNoncurrentVersions; 0 when unset.
	NewerNoncurrentVersions int64
}

// Configuration is a normalized bucket lifecycle configuration.
type Configuration struct {
	Rules []Rule
}

// Category classifies a validation error the way S3 reports it.
type Category string

// Validation error categories, named after the S3 error codes they map to.
const (
	CategoryMalformedXML    Category = "MalformedXML"
	CategoryInvalidArgument Category = "InvalidArgument"
	CategoryInvalidRequest  Category = "InvalidRequest"
)

// ErrInvalidConfiguration matches every *ValidationError through errors.Is.
var ErrInvalidConfiguration = errors.New("invalid lifecycle configuration")

// ValidationError reports an invalid lifecycle configuration.
type ValidationError struct {
	Category Category
	Message  string
}

func (e *ValidationError) Error() string { return e.Message }

// Is reports whether target is ErrInvalidConfiguration.
func (e *ValidationError) Is(target error) bool { return target == ErrInvalidConfiguration }

func malformed(format string, args ...any) error {
	return &ValidationError{CategoryMalformedXML, fmt.Sprintf(format, args...)}
}

func invalidArgument(format string, args ...any) error {
	return &ValidationError{CategoryInvalidArgument, fmt.Sprintf(format, args...)}
}

func invalidRequest(format string, args ...any) error {
	return &ValidationError{CategoryInvalidRequest, fmt.Sprintf(format, args...)}
}

const (
	msgInvalidNoncurrentDays = "'NoncurrentDays' for NoncurrentVersionExpiration action must be a positive integer"
	msgInvalidNewerVersions  = "'NewerNoncurrentVersions' for NoncurrentVersionExpiration action must be an integer between 1 and 100"
)

// RuleInput is a rule as the management API receives it. A nil pointer is an
// absent field.
type RuleInput struct {
	ID         string
	Status     string
	Filter     *FilterInput
	Expiration *ExpirationInput
}

// FilterInput is a rule filter. Only the empty prefix is supported.
type FilterInput struct {
	Prefix string
}

// ExpirationInput is a NoncurrentVersionExpiration action.
type ExpirationInput struct {
	NoncurrentDays          *int64
	NewerNoncurrentVersions *int64
}

// Normalize validates rules received through the management API and returns
// the normalized configuration, with generated IDs for rules that have none.
// Errors are *ValidationError.
func Normalize(rules []RuleInput) (Configuration, error) {
	if err := checkRuleCount(len(rules)); err != nil {
		return Configuration{}, err
	}
	out := make([]Rule, len(rules))
	for i, in := range rules {
		n := i + 1
		if in.Filter == nil {
			return Configuration{}, malformed("Rule %d must contain filter", n)
		}
		id, err := checkRuleID(in.ID, n)
		if err != nil {
			return Configuration{}, err
		}
		status, err := checkStatus(in.Status, n)
		if err != nil {
			return Configuration{}, err
		}
		if in.Expiration == nil {
			return Configuration{}, malformed("Rule %d noncurrentVersionExpiration must be an object", n)
		}
		if in.Expiration.NoncurrentDays == nil {
			return Configuration{}, malformed("Rule %d noncurrentVersionExpiration must contain noncurrentDays", n)
		}
		days, newer, err := checkExpiration(*in.Expiration.NoncurrentDays, in.Expiration.NewerNoncurrentVersions)
		if err != nil {
			return Configuration{}, err
		}
		if in.Filter.Prefix != "" {
			return Configuration{}, malformed("Rule %d uses a lifecycle filter that is not supported in v1", n)
		}
		out[i] = Rule{ID: id, Status: status, NoncurrentDays: days, NewerNoncurrentVersions: newer}
	}
	return finishRules(out)
}

func checkRuleCount(n int) error {
	if n < 1 || n > MaxRules {
		return malformed("Lifecycle configuration must contain between 1 and %d rules", MaxRules)
	}
	return nil
}

func checkStatus(s string, n int) (Status, error) {
	switch Status(s) {
	case StatusEnabled, StatusDisabled:
		return Status(s), nil
	}
	return "", malformed("Rule %d Status must be Enabled or Disabled", n)
}

// checkRuleID validates an explicit rule ID; the empty ID means none.
func checkRuleID(id string, n int) (string, error) {
	if id == "" {
		return "", nil
	}
	if utf16Len(id) > MaxRuleIDLength {
		return "", invalidArgument("Rule %d ID must be %d characters or fewer", n, MaxRuleIDLength)
	}
	// IDs written through the management API must round-trip through S3 XML.
	if !validXMLString(id) {
		return "", invalidArgument("Rule %d ID must contain only valid XML 1.0 characters", n)
	}
	return id, nil
}

func checkExpiration(days int64, newer *int64) (int64, int64, error) {
	if days < 1 {
		return 0, 0, invalidArgument(msgInvalidNoncurrentDays)
	}
	if days > MaxNoncurrentDays {
		return 0, 0, invalidArgument("The integer value must be less than or equal to %d.", MaxNoncurrentDays)
	}
	if newer == nil {
		return days, 0, nil
	}
	if *newer < 1 || *newer > MaxNewerNoncurrentVersions {
		return 0, 0, invalidArgument(msgInvalidNewerVersions)
	}
	return days, *newer, nil
}

// finishRules assigns generated IDs and checks that IDs are unique.
func finishRules(rules []Rule) (Configuration, error) {
	assignRuleIDs(rules)
	seen := make(map[string]struct{}, len(rules))
	for _, r := range rules {
		if _, dup := seen[r.ID]; dup {
			return Configuration{}, invalidArgument("Rule ID must be unique. Found same ID for more than one rule")
		}
		seen[r.ID] = struct{}{}
	}
	return Configuration{Rules: rules}, nil
}

// assignRuleIDs gives every rule without an ID one derived from its content:
// rule-<sha256 of the canonical JSON>, with a -N suffix on collisions. IDs given
// explicitly are reserved first, so the result does not depend on where the
// explicit rules sit.
func assignRuleIDs(rules []Rule) {
	used := make(map[string]struct{}, len(rules))
	for _, r := range rules {
		if r.ID != "" {
			used[r.ID] = struct{}{}
		}
	}
	next := make(map[string]int)
	for i := range rules {
		if rules[i].ID != "" {
			continue
		}
		sum := sha256.Sum256(ruleContent(rules[i]))
		base := "rule-" + hex.EncodeToString(sum[:])
		collision := next[base]
		id := base
		if collision > 0 {
			id = base + "-" + strconv.Itoa(collision)
		}
		for {
			if _, taken := used[id]; !taken {
				break
			}
			collision++
			id = base + "-" + strconv.Itoa(collision)
		}
		used[id] = struct{}{}
		next[base] = collision + 1
		rules[i].ID = id
	}
}

// ruleContent is the rule without its ID as JSON with sorted keys, the input
// of a generated ID. It must stay stable: changing it changes stored IDs.
func ruleContent(r Rule) []byte {
	b := []byte(`{"filter":{},"noncurrentVersionExpiration":{`)
	if r.NewerNoncurrentVersions != 0 {
		b = append(b, `"newerNoncurrentVersions":`...)
		b = strconv.AppendInt(b, r.NewerNoncurrentVersions, 10)
		b = append(b, ',')
	}
	b = append(b, `"noncurrentDays":`...)
	b = strconv.AppendInt(b, r.NoncurrentDays, 10)
	b = append(b, `},"status":`...)
	b = strconv.AppendQuote(b, string(r.Status))
	return append(b, '}')
}

// Equal reports whether two configurations have the same rules, ignoring rule
// order. A nil left side, no configuration, is never equal.
func Equal(left *Configuration, right Configuration) bool {
	if left == nil || len(left.Rules) != len(right.Rules) {
		return false
	}
	byID := make(map[string]Rule, len(right.Rules))
	for _, r := range right.Rules {
		byID[r.ID] = r
	}
	for _, r := range left.Rules {
		if c, ok := byID[r.ID]; !ok || c != r {
			return false
		}
	}
	return true
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// validXMLString reports whether s is valid UTF-8 made only of XML 1.0
// characters.
func validXMLString(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if !isXMLChar(r) {
			return false
		}
	}
	return true
}

func isXMLChar(r rune) bool {
	return r == 0x9 || r == 0xA || r == 0xD ||
		(r >= 0x20 && r <= 0xD7FF) ||
		(r >= 0xE000 && r <= 0xFFFD) ||
		(r >= 0x10000 && r <= 0x10FFFF)
}
