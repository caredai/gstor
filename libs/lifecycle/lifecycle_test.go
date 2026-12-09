package lifecycle

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func ptr(v int64) *int64 { return &v }

var generatedID = regexp.MustCompile(`^rule-[0-9a-f]{64}$`)

// s3Doc wraps rule elements in a LifecycleConfiguration document.
func s3Doc(rules ...string) string {
	return `<?xml version="1.0" encoding="UTF-8"?><LifecycleConfiguration xmlns="` + S3Namespace + `">` +
		strings.Join(rules, "") + `</LifecycleConfiguration>`
}

func parseS3(t *testing.T, doc string) (Configuration, error) {
	t.Helper()
	return ParseS3(strings.NewReader(doc))
}

func wantValidation(t *testing.T, err error, category Category, message string) {
	t.Helper()
	var ve *ValidationError
	if !errors.As(err, &ve) || !errors.Is(err, ErrInvalidConfiguration) {
		t.Fatalf("error = %v, want *ValidationError", err)
	}
	if ve.Category != category || !strings.Contains(ve.Message, message) {
		t.Errorf("error = %s %q, want = %s %q", ve.Category, ve.Message, category, message)
	}
}

const enabled30 = `<Rule><Status>Enabled</Status><Filter/><NoncurrentVersionExpiration><NoncurrentDays>30</NoncurrentDays></NoncurrentVersionExpiration></Rule>`

// source: src/storage/lifecycle/configuration.test.ts:47
func TestParseS3RoundTrip(t *testing.T) {
	got, err := parseS3(t, s3Doc(
		`<Rule><ID>keep-two</ID><Status>Enabled</Status><Filter></Filter>
		<NoncurrentVersionExpiration><NoncurrentDays> 30 </NoncurrentDays><NewerNoncurrentVersions>
2
</NewerNoncurrentVersions></NoncurrentVersionExpiration></Rule>`,
		`<Rule>
		  <Status>Disabled</Status>
		  <Filter><Prefix></Prefix></Filter>
		  <NoncurrentVersionExpiration><NoncurrentDays>7</NoncurrentDays></NoncurrentVersionExpiration>
		</Rule>`,
	))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Rules) != 2 {
		t.Fatalf("rules = %d, want = 2", len(got.Rules))
	}
	if want := (Rule{ID: "keep-two", Status: StatusEnabled, NoncurrentDays: 30, NewerNoncurrentVersions: 2}); got.Rules[0] != want {
		t.Errorf("rule 1 = %+v, want = %+v", got.Rules[0], want)
	}
	r := got.Rules[1]
	if !generatedID.MatchString(r.ID) || r.Status != StatusDisabled || r.NoncurrentDays != 7 || r.NewerNoncurrentVersions != 0 {
		t.Errorf("rule 2 = %+v", r)
	}
	back, err := ParseS3(strings.NewReader(string(MarshalS3(got))))
	if err != nil || !slices.Equal(back.Rules, got.Rules) {
		t.Errorf("round trip = %+v, %v, want = %+v", back, err, got)
	}
	again, err := Normalize(toInputs(got))
	if err != nil || !slices.Equal(again.Rules, got.Rules) {
		t.Errorf("Normalize(normalized) = %+v, %v, want = %+v", again, err, got)
	}
}

func toInputs(c Configuration) []RuleInput {
	var in []RuleInput
	for _, r := range c.Rules {
		e := &ExpirationInput{NoncurrentDays: ptr(r.NoncurrentDays)}
		if r.NewerNoncurrentVersions != 0 {
			e.NewerNoncurrentVersions = ptr(r.NewerNoncurrentVersions)
		}
		in = append(in, RuleInput{ID: r.ID, Status: string(r.Status), Filter: &FilterInput{}, Expiration: e})
	}
	return in
}

// source: src/storage/lifecycle/configuration.test.ts:263
func TestGeneratedIDsAreStable(t *testing.T) {
	tests := []struct {
		rule RuleInput
		want string
	}{
		{
			RuleInput{Status: "Enabled", Filter: &FilterInput{}, Expiration: &ExpirationInput{NoncurrentDays: ptr(30)}},
			"rule-b1edf8f10cd725d14ea3363516fdc65e2abf5067496cd29f93e4e096973af83b",
		},
		{
			RuleInput{Status: "Disabled", Filter: &FilterInput{}, Expiration: &ExpirationInput{NoncurrentDays: ptr(1), NewerNoncurrentVersions: ptr(100)}},
			"rule-0c581528b548f40a7eadbe92a33200d5b0848abe25fb87954e2c16af02d892ff",
		},
		{
			RuleInput{Status: "Disabled", Filter: &FilterInput{}, Expiration: &ExpirationInput{NoncurrentDays: ptr(2147483647), NewerNoncurrentVersions: ptr(1)}},
			"rule-a9a5c3722f173c1246ffaaac52f366bf4c84aa75872de5b23a71347c7c3dec0c",
		},
	}
	for _, tt := range tests {
		got, err := Normalize([]RuleInput{tt.rule})
		if err != nil || got.Rules[0].ID != tt.want {
			t.Errorf("Normalize(%+v) id = %v, %v, want = %s", tt.rule, got.Rules, err, tt.want)
		}
	}
	// An empty ID is no ID, in both shapes.
	// source: src/storage/lifecycle/configuration.test.ts:229
	omitted, _ := parseS3(t, s3Doc(enabled30))
	empty, _ := parseS3(t, s3Doc(strings.Replace(enabled30, "<Rule>", "<Rule><ID></ID>", 1)))
	if omitted.Rules[0].ID != tests[0].want || empty.Rules[0].ID != tests[0].want {
		t.Errorf("empty ID = %q, omitted = %q, want = %q", empty.Rules[0].ID, omitted.Rules[0].ID, tests[0].want)
	}
}

// source: src/storage/lifecycle/configuration.test.ts:285
func TestGeneratedIDCollisions(t *testing.T) {
	disabled7 := `<Rule><Status>Disabled</Status><Filter/><NoncurrentVersionExpiration><NoncurrentDays>7</NoncurrentDays></NoncurrentVersionExpiration></Rule>`
	a, _ := parseS3(t, s3Doc(enabled30, disabled7))
	b, _ := parseS3(t, s3Doc(disabled7, enabled30))
	if a.Rules[0].ID != b.Rules[1].ID || a.Rules[1].ID != b.Rules[0].ID {
		t.Errorf("IDs depend on order: %v, %v", a.Rules, b.Rules)
	}
	dup, _ := parseS3(t, s3Doc(enabled30, enabled30))
	if dup.Rules[1].ID != dup.Rules[0].ID+"-1" {
		t.Errorf("duplicate IDs = %q, %q", dup.Rules[0].ID, dup.Rules[1].ID)
	}
	base := a.Rules[0].ID
	explicit, err := parseS3(t, s3Doc(enabled30, strings.Replace(disabled7, "<Rule>", "<Rule><ID>"+base+"</ID>", 1)))
	if err != nil || explicit.Rules[0].ID != base+"-1" || explicit.Rules[1].ID != base {
		t.Errorf("explicit collision = %v, %v", explicit.Rules, err)
	}
}

// source: src/storage/lifecycle/configuration.test.ts:328
func TestGeneratedIDsAtRuleLimit(t *testing.T) {
	rule := RuleInput{Status: "Enabled", Filter: &FilterInput{}, Expiration: &ExpirationInput{NoncurrentDays: ptr(30)}}
	const base = "rule-b1edf8f10cd725d14ea3363516fdc65e2abf5067496cd29f93e4e096973af83b"
	reserved := []string{base, base + "-1", base + "-3"}
	var in []RuleInput
	for range 997 {
		in = append(in, rule)
	}
	for _, id := range reserved {
		r := rule
		r.ID = id
		in = append(in, r)
	}
	got, err := Normalize(in)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{base + "-2"}
	for i := range 996 {
		want = append(want, fmt.Sprintf("%s-%d", base, i+4))
	}
	want = append(want, reserved...)
	var ids []string
	for _, r := range got.Rules {
		ids = append(ids, r.ID)
	}
	if !slices.Equal(ids, want) {
		t.Errorf("ids differ: got = %v…, want = %v…", ids[:3], want[:3])
	}
	back, err := ParseS3(strings.NewReader(string(MarshalS3(got))))
	if err != nil || !slices.Equal(back.Rules, got.Rules) {
		t.Errorf("S3 round trip at the rule limit failed: %v", err)
	}
}

// source: src/storage/lifecycle/configuration.test.ts:355
func TestEqual(t *testing.T) {
	c, err := parseS3(t, s3Doc(
		`<Rule><ID>first</ID><Status>Enabled</Status><Filter/><NoncurrentVersionExpiration><NoncurrentDays>30</NoncurrentDays></NoncurrentVersionExpiration></Rule>`,
		`<Rule><ID>second</ID><Status>Disabled</Status><Filter/><NoncurrentVersionExpiration><NoncurrentDays>7</NoncurrentDays></NoncurrentVersionExpiration></Rule>`,
	))
	if err != nil {
		t.Fatal(err)
	}
	reversed := Configuration{Rules: slices.Clone(c.Rules)}
	slices.Reverse(reversed.Rules)
	renamed := Configuration{Rules: slices.Clone(c.Rules)}
	for i := range renamed.Rules {
		renamed.Rules[i].ID += "-renamed"
	}
	changed := Configuration{Rules: slices.Clone(c.Rules)}
	changed.Rules[0].NewerNoncurrentVersions = 2
	tests := []struct {
		left  *Configuration
		right Configuration
		want  bool
	}{
		{&c, reversed, true},
		{&c, renamed, false},
		{&c, changed, false},
		{&c, Configuration{Rules: slices.Clone(c.Rules)}, true},
		{nil, c, false},
	}
	for i, tt := range tests {
		if got := Equal(tt.left, tt.right); got != tt.want {
			t.Errorf("case %d: Equal = %v, want = %v", i, got, tt.want)
		}
	}
}

// source: src/storage/lifecycle/configuration.test.ts:420
func TestParseS3Namespace(t *testing.T) {
	if _, err := parseS3(t, s3Doc(enabled30)); err != nil {
		t.Errorf("S3 namespace: %v", err)
	}
	if _, err := parseS3(t, `<LifecycleConfiguration>`+enabled30+`</LifecycleConfiguration>`); err != nil {
		t.Errorf("no namespace: %v", err)
	}
	_, err := parseS3(t, `<LifecycleConfiguration xmlns="urn:not-s3">`+enabled30+`</LifecycleConfiguration>`)
	wantValidation(t, err, CategoryMalformedXML, "invalid XML namespace")
	_, err = parseS3(t, `<LifecycleConfiguration foo="bar">`+enabled30+`</LifecycleConfiguration>`)
	wantValidation(t, err, CategoryMalformedXML, "LifecycleConfiguration attributes contains unsupported field foo")
}

// source: src/storage/lifecycle/configuration.test.ts:447
func TestRuleCount(t *testing.T) {
	got, err := parseS3(t, s3Doc(slices.Repeat([]string{enabled30}, MaxRules)...))
	if err != nil || len(got.Rules) != MaxRules {
		t.Errorf("1000 rules = %d, %v", len(got.Rules), err)
	}
	_, err = parseS3(t, s3Doc(slices.Repeat([]string{enabled30}, MaxRules+1)...))
	wantValidation(t, err, CategoryMalformedXML, "between 1 and 1000")
	_, err = Normalize(nil)
	wantValidation(t, err, CategoryMalformedXML, "between 1 and 1000")
}

// source: src/storage/lifecycle/configuration.test.ts:469
func TestParseS3InvalidRules(t *testing.T) {
	tests := []struct {
		rule     string
		category Category
		message  string
	}{
		{
			`<Rule><Status>Enabled</Status><Filter/><NoncurrentVersionExpiration><NoncurrentDays>0</NoncurrentDays></NoncurrentVersionExpiration></Rule>`,
			CategoryInvalidArgument, msgInvalidNoncurrentDays,
		},
		{
			`<Rule><Status>Enabled</Status><Filter/><NoncurrentVersionExpiration><NoncurrentDays>2147483648</NoncurrentDays></NoncurrentVersionExpiration></Rule>`,
			CategoryInvalidArgument, "The integer value must be less than or equal to 2147483647.",
		},
		{
			`<Rule><Status>Enabled</Status><Filter/><NoncurrentVersionExpiration><NoncurrentDays>-1</NoncurrentDays></NoncurrentVersionExpiration></Rule>`,
			CategoryInvalidArgument, msgInvalidNoncurrentDays,
		},
		{
			`<Rule><Status>Enabled</Status><Filter/><NoncurrentVersionExpiration><NoncurrentDays>1</NoncurrentDays><NewerNoncurrentVersions>101</NewerNoncurrentVersions></NoncurrentVersionExpiration></Rule>`,
			CategoryInvalidArgument, msgInvalidNewerVersions,
		},
		{
			`<Rule><ID>` + strings.Repeat("x", 256) + `</ID><Status>Enabled</Status><Filter/><NoncurrentVersionExpiration><NoncurrentDays>1</NoncurrentDays></NoncurrentVersionExpiration></Rule>`,
			CategoryInvalidArgument, "Rule 1 ID must be 255 characters or fewer",
		},
		{
			`<Rule><Status>Enabled</Status><Prefix></Prefix><NoncurrentVersionExpiration><NoncurrentDays>1</NoncurrentDays><NewerNoncurrentVersions>2</NewerNoncurrentVersions></NoncurrentVersionExpiration></Rule>`,
			CategoryInvalidRequest, "Rule 1 contains unsupported element Prefix; use Filter instead",
		},
		{
			`<Rule><Status>Enabled</Status><Prefix></Prefix><Filter/><NoncurrentVersionExpiration><NoncurrentDays>30</NoncurrentDays></NoncurrentVersionExpiration></Rule>`,
			CategoryInvalidRequest, "Rule 1 contains unsupported element Prefix; use Filter instead",
		},
		{
			`<Rule><Status>Enabled</Status><Filter/></Rule>`,
			CategoryInvalidRequest, "Rule 1 must contain NoncurrentVersionExpiration",
		},
		{
			`<Rule><Status>Enabled</Status><NoncurrentVersionExpiration><NoncurrentDays>1</NoncurrentDays></NoncurrentVersionExpiration></Rule>`,
			CategoryMalformedXML, "Rule 1 must contain Filter",
		},
		{
			`<Rule><Status>Enabled</Status><Filter/><Expiration><Days>1</Days></Expiration></Rule>`,
			CategoryInvalidRequest, "Rule 1 contains unsupported element Expiration",
		},
		{
			`<Rule><Status>Enabled</Status><Filter/><FutureAction><Days>1</Days></FutureAction></Rule>`,
			CategoryMalformedXML, "Rule 1 contains unsupported element FutureAction",
		},
		{
			`<Rule><Status>Enabled</Status><Filter/><NoncurrentVersionExpiration/></Rule>`,
			CategoryMalformedXML, "Rule 1 NoncurrentVersionExpiration must be an object",
		},
		{
			`<Rule><Status>Enabled</Status><Filter/><NoncurrentVersionExpiration><NewerNoncurrentVersions>1</NewerNoncurrentVersions></NoncurrentVersionExpiration></Rule>`,
			CategoryMalformedXML, "Rule 1 NoncurrentVersionExpiration must contain NoncurrentDays",
		},
		{
			`<Rule><Status>Enabled</Status><Filter/><NoncurrentVersionExpiration><NoncurrentDays>1</NoncurrentDays><Unexpected>true</Unexpected></NoncurrentVersionExpiration></Rule>`,
			CategoryMalformedXML, "Rule 1 expiration contains unsupported field Unexpected",
		},
		{
			`<Rule><Status>Foo</Status><Filter/><NoncurrentVersionExpiration><NoncurrentDays>1</NoncurrentDays></NoncurrentVersionExpiration></Rule>`,
			CategoryMalformedXML, "Rule 1 Status must be Enabled or Disabled",
		},
		{
			`<Rule><ID><X/></ID><Status>Enabled</Status><Filter/><NoncurrentVersionExpiration><NoncurrentDays>1</NoncurrentDays></NoncurrentVersionExpiration></Rule>`,
			CategoryMalformedXML, "Rule 1 ID must be a string",
		},
		{
			`<Rule>text</Rule>`,
			CategoryMalformedXML, "Rule 1 must be an object",
		},
		{
			`<Rule><Status>Enabled</Status><Filter>x</Filter><NoncurrentVersionExpiration><NoncurrentDays>1</NoncurrentDays></NoncurrentVersionExpiration></Rule>`,
			CategoryMalformedXML, "Rule 1 Filter must be an object",
		},
		{
			`<Rule><Status>Enabled</Status><Filter/><NoncurrentVersionExpiration><NoncurrentDays>1e3</NoncurrentDays></NoncurrentVersionExpiration></Rule>`,
			CategoryInvalidArgument, msgInvalidNoncurrentDays,
		},
		{
			`<Rule><Status>Enabled</Status><Filter/><NoncurrentVersionExpiration><NoncurrentDays>9007199254740992</NoncurrentDays></NoncurrentVersionExpiration></Rule>`,
			CategoryInvalidArgument, msgInvalidNoncurrentDays,
		},
	}
	for _, tt := range tests {
		_, err := parseS3(t, s3Doc(tt.rule))
		wantValidation(t, err, tt.category, tt.message)
	}
}

// source: src/storage/lifecycle/configuration.test.ts:681
func TestParseS3UnsupportedFilters(t *testing.T) {
	tests := []struct {
		filter   string
		category Category
	}{
		{`<Prefix>logs/</Prefix>`, CategoryInvalidRequest},
		{`<ObjectSizeGreaterThan>1</ObjectSizeGreaterThan>`, CategoryInvalidRequest},
		{`<ObjectSizeLessThan>100</ObjectSizeLessThan>`, CategoryInvalidRequest},
		{`<And><Prefix>logs/</Prefix><Tag><Key>retention</Key><Value>short</Value></Tag></And>`, CategoryInvalidRequest},
		{`<Tag><Key>retention</Key><Value>short</Value></Tag>`, CategoryInvalidRequest},
		{`<FuturePredicate>true</FuturePredicate>`, CategoryMalformedXML},
		{`<Prefix></Prefix><Tag><Key>retention</Key><Value>short</Value></Tag>`, CategoryMalformedXML},
	}
	for _, tt := range tests {
		_, err := parseS3(t, s3Doc(`<Rule><Status>Enabled</Status><Filter>`+tt.filter+`</Filter><NoncurrentVersionExpiration><NoncurrentDays>1</NoncurrentDays></NoncurrentVersionExpiration></Rule>`))
		wantValidation(t, err, tt.category, "Rule 1 uses a lifecycle filter that is not supported in v1")
	}
}

// source: src/storage/lifecycle/configuration.test.ts:706
func TestDuplicateRuleIDs(t *testing.T) {
	_, err := parseS3(t, s3Doc(
		`<Rule><ID>duplicate</ID><Status>Enabled</Status><Filter/><NoncurrentVersionExpiration><NoncurrentDays>1</NoncurrentDays></NoncurrentVersionExpiration></Rule>`,
		`<Rule><ID>duplicate</ID><Status>Disabled</Status><Filter/><NoncurrentVersionExpiration><NoncurrentDays>2</NoncurrentDays></NoncurrentVersionExpiration></Rule>`,
	))
	wantValidation(t, err, CategoryInvalidArgument, "Rule ID must be unique. Found same ID for more than one rule")
}

func TestParseS3MalformedDocuments(t *testing.T) {
	tests := []struct{ doc, message string }{
		{"", "Invalid XML payload"},
		{"<LifecycleConfiguration>", "Invalid XML payload"},
		{`<!DOCTYPE x [<!ENTITY a "b">]><LifecycleConfiguration/>`, "DOCTYPE is not supported"},
		{`<LifecycleConfiguration>&undefined;</LifecycleConfiguration>`, "Invalid XML payload"},
		{`<LifecycleConfiguration/><Other/>`, "single root element"},
		{`<Other/>`, "Lifecycle configuration contains unsupported field Other"},
		{`<LifecycleConfiguration/>`, "LifecycleConfiguration must be an object"},
		{`<LifecycleConfiguration><Rules/></LifecycleConfiguration>`, "LifecycleConfiguration contains unsupported field Rules"},
		{`<LifecycleConfiguration><s3:Rule xmlns:s3="` + S3Namespace + `"/></LifecycleConfiguration>`, "LifecycleConfiguration contains unsupported field s3:Rule"},
	}
	for _, tt := range tests {
		_, err := parseS3(t, tt.doc)
		wantValidation(t, err, CategoryMalformedXML, tt.message)
	}
	if _, err := parseS3(t, "\uFEFF<!-- c --><?pi x?>"+s3Doc(enabled30)[len(`<?xml version="1.0" encoding="UTF-8"?>`):]); err != nil {
		t.Errorf("BOM, comment and processing instruction: %v", err)
	}
}

// source: src/storage/lifecycle/configuration.test.ts:94
func TestNormalize(t *testing.T) {
	base := RuleInput{Status: "Enabled", Expiration: &ExpirationInput{NoncurrentDays: ptr(30), NewerNoncurrentVersions: ptr(2)}}
	a, b := base, base
	a.Filter, b.Filter = &FilterInput{}, &FilterInput{Prefix: ""}
	ca, err1 := Normalize([]RuleInput{a})
	cb, err2 := Normalize([]RuleInput{b})
	if err1 != nil || err2 != nil || !Equal(&ca, cb) {
		t.Errorf("empty prefix: %v %v %v %v", ca, cb, err1, err2)
	}

	tests := []struct {
		rule     RuleInput
		category Category
		message  string
	}{
		{RuleInput{Status: "Enabled", Expiration: &ExpirationInput{NoncurrentDays: ptr(30)}}, CategoryMalformedXML, "Rule 1 must contain filter"},
		{RuleInput{Status: "Enabled", Filter: &FilterInput{}}, CategoryMalformedXML, "Rule 1 noncurrentVersionExpiration must be an object"},
		{RuleInput{Status: "Enabled", Filter: &FilterInput{}, Expiration: &ExpirationInput{}}, CategoryMalformedXML, "Rule 1 noncurrentVersionExpiration must contain noncurrentDays"},
		{RuleInput{Status: "Foo", Filter: &FilterInput{}, Expiration: &ExpirationInput{NoncurrentDays: ptr(1)}}, CategoryMalformedXML, "Rule 1 Status must be Enabled or Disabled"},
		{RuleInput{Status: "Enabled", Filter: &FilterInput{Prefix: "logs/"}, Expiration: &ExpirationInput{NoncurrentDays: ptr(1)}}, CategoryMalformedXML, "Rule 1 uses a lifecycle filter that is not supported in v1"},
		{RuleInput{Status: "Enabled", Filter: &FilterInput{}, Expiration: &ExpirationInput{NoncurrentDays: ptr(0)}}, CategoryInvalidArgument, msgInvalidNoncurrentDays},
		{RuleInput{Status: "Enabled", Filter: &FilterInput{}, Expiration: &ExpirationInput{NoncurrentDays: ptr(1), NewerNoncurrentVersions: ptr(0)}}, CategoryInvalidArgument, msgInvalidNewerVersions},
	}
	for _, tt := range tests {
		_, err := Normalize([]RuleInput{tt.rule})
		wantValidation(t, err, tt.category, tt.message)
	}
}

// source: src/storage/lifecycle/configuration.test.ts:603
func TestRuleIDValidation(t *testing.T) {
	rule := func(id string) []RuleInput {
		return []RuleInput{{ID: id, Status: "Enabled", Filter: &FilterInput{}, Expiration: &ExpirationInput{NoncurrentDays: ptr(1)}}}
	}
	for _, id := range []string{
		strings.Repeat("a", 255),
		strings.Repeat("é", 255),
		strings.Repeat("😀", 127),
		strings.Repeat("😀", 127) + "a",
		"\t\n\r &<>é퟿�😀",
	} {
		got, err := Normalize(rule(id))
		if err != nil || got.Rules[0].ID != id {
			t.Errorf("Normalize(ID %.12q) = %v, want = accepted", id, err)
			continue
		}
		back, err := ParseS3(strings.NewReader(string(MarshalS3(got))))
		if err != nil || back.Rules[0].ID != id {
			t.Errorf("S3 round trip of ID %.12q = %v, %v", id, back.Rules, err)
		}
	}
	for _, id := range []string{
		strings.Repeat("a", 256),
		strings.Repeat("é", 256),
		strings.Repeat("😀", 127) + "aa",
		strings.Repeat("😀", 128),
	} {
		_, err := Normalize(rule(id))
		wantValidation(t, err, CategoryInvalidArgument, "Rule 1 ID must be 255 characters or fewer")
	}
	for _, id := range []string{"a\x00b", "a\x01b", "a\x0Bb", "a\x1Fb", "a\xED\xA0\x80b", "a\xFFb", "a￾b", "a￿b"} {
		_, err := Normalize(rule(id))
		wantValidation(t, err, CategoryInvalidArgument, "Rule 1 ID must contain only valid XML 1.0 characters")
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func cutoffAt(t *testing.T, s string) Cutoff {
	return Cutoff{Time: mustTime(t, s)}
}

func enabledRule(days, newer int64) Rule {
	return Rule{ID: "r", Status: StatusEnabled, NoncurrentDays: days, NewerNoncurrentVersions: newer}
}

// source: src/storage/lifecycle/configuration.test.ts:736
func TestCompile(t *testing.T) {
	snapshot := mustTime(t, "2026-08-06T00:00:00Z")
	for _, newer := range []int64{0, 1, 100} {
		got, err := Compile(Configuration{Rules: []Rule{enabledRule(1, newer)}}, snapshot)
		want := []EvaluationRule{{Cutoff: cutoffAt(t, "2026-08-05T00:00:00Z"), NewerNoncurrentVersions: newer}}
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("Compile(newer=%d) = %v, %v, want = %v", newer, got, err, want)
		}
	}
	// source: src/storage/lifecycle/configuration.test.ts:767
	for _, newer := range []int64{-1, 101} {
		for _, rules := range [][]Rule{{enabledRule(1, newer)}, {enabledRule(1, newer), enabledRule(1, 1)}} {
			_, err := Compile(Configuration{Rules: rules}, snapshot)
			wantValidation(t, err, CategoryMalformedXML, "NewerNoncurrentVersions must be between 1 and 100")
		}
	}
}

// source: src/storage/lifecycle/configuration.test.ts:798
func TestCompileStrictUTCCutoff(t *testing.T) {
	snapshot := mustTime(t, "2026-08-06T17:42:01Z")
	got, err := NoncurrentCutoff(snapshot, 30)
	if err != nil || got != cutoffAt(t, "2026-07-07T00:00:00Z") {
		t.Errorf("NoncurrentCutoff = %v, %v", got, err)
	}
	rules, err := Compile(Configuration{Rules: []Rule{
		enabledRule(30, 3),
		{ID: "d", Status: StatusDisabled, NoncurrentDays: 1},
	}}, snapshot)
	want := []EvaluationRule{{Cutoff: cutoffAt(t, "2026-07-07T00:00:00Z"), NewerNoncurrentVersions: 3}}
	if err != nil || !slices.Equal(rules, want) {
		t.Errorf("Compile = %v, %v, want = %v", rules, err, want)
	}
	// A local time zone does not move the day boundary.
	// source: src/storage/lifecycle/configuration.test.ts:929
	la, err := time.LoadLocation("America/Los_Angeles")
	if err == nil {
		got, _ := NoncurrentCutoff(mustTime(t, "2026-03-09T07:30:00Z").In(la), 1)
		if got != cutoffAt(t, "2026-03-08T00:00:00Z") {
			t.Errorf("NoncurrentCutoff in %v = %v", la, got)
		}
	}
}

// source: src/storage/lifecycle/configuration.test.ts:830
func TestCompilePrunesDominatedRules(t *testing.T) {
	got, err := Compile(Configuration{Rules: []Rule{
		enabledRule(30, 3),
		enabledRule(10, 2),
		enabledRule(5, 5),
		enabledRule(60, 0),
		enabledRule(60, 4),
	}}, mustTime(t, "2026-08-06T17:42:01Z"))
	want := []EvaluationRule{
		{Cutoff: cutoffAt(t, "2026-07-27T00:00:00Z"), NewerNoncurrentVersions: 2},
		{Cutoff: cutoffAt(t, "2026-08-01T00:00:00Z"), NewerNoncurrentVersions: 5},
		{Cutoff: cutoffAt(t, "2026-06-07T00:00:00Z")},
	}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("Compile = %v, %v, want = %v", got, err, want)
	}
	// Equal rules keep the first.
	got, _ = Compile(Configuration{Rules: []Rule{enabledRule(7, 0), enabledRule(7, 0)}}, mustTime(t, "2026-08-06T00:00:00Z"))
	if len(got) != 1 {
		t.Errorf("equal rules compiled to %v", got)
	}
}

// source: src/storage/lifecycle/configuration.test.ts:891
func TestCompileNegativeInfinity(t *testing.T) {
	snapshot := mustTime(t, "2026-08-06T17:42:01Z")
	got, err := Compile(Configuration{Rules: []Rule{enabledRule(MaxNoncurrentDays, 0)}}, snapshot)
	if err != nil || !slices.Equal(got, []EvaluationRule{{Cutoff: Cutoff{NegativeInfinity: true}}}) {
		t.Errorf("Compile(max days) = %v, %v", got, err)
	}
	julian := time.Date(-4713, 11, 26, 0, 0, 0, 0, time.UTC)
	if c, _ := NoncurrentCutoff(julian, 1); c != (Cutoff{Time: time.Date(-4713, 11, 25, 0, 0, 0, 0, time.UTC)}) {
		t.Errorf("cutoff one day after Julian day zero = %v", c)
	}
	for _, days := range []int64{1, 2} {
		if c, _ := NoncurrentCutoff(julian.AddDate(0, 0, -1), days); !c.NegativeInfinity {
			t.Errorf("cutoff at Julian day zero minus %d = %v, want = -infinity", days, c)
		}
	}
	// source: src/storage/lifecycle/configuration.test.ts:914
	got, _ = Compile(Configuration{Rules: []Rule{enabledRule(MaxNoncurrentDays, 0), enabledRule(1, 0)}}, mustTime(t, "2026-08-06T00:00:00Z"))
	if !slices.Equal(got, []EvaluationRule{{Cutoff: cutoffAt(t, "2026-08-05T00:00:00Z")}}) {
		t.Errorf("finite cutoff does not dominate: %v", got)
	}
}

// source: src/storage/lifecycle/evaluation.test.ts:4
func TestCheckDeleteBatchSize(t *testing.T) {
	for _, size := range []int{0, -1, 49} {
		if err := CheckDeleteBatchSize(size); err == nil || !strings.Contains(err.Error(), "between 1 and 48") {
			t.Errorf("CheckDeleteBatchSize(%d) = %v", size, err)
		}
	}
	if _, err := Batches(Page{}, 0); err == nil {
		t.Error("Batches(size 0) succeeded")
	}
}

// source: src/storage/lifecycle/evaluation.test.ts:26
func TestBatches(t *testing.T) {
	cases := []struct {
		length, size int
		selectivity  string
	}{
		{0, 48, "none"},
		{1, 1, "all"},
		{48, 48, "all"},
		{49, 48, "all"},
		{96, 48, "all"},
		{100, 48, "all"},
		{480, 48, "all"},
		{100, 1, "sparse"},
		{100, 2, "sparse"},
		{100, 17, "sparse"},
		{480, 48, "sparse"},
		{480, 48, "none"},
	}
	base := mustTime(t, "2026-08-01T00:00:00Z")
	for _, tc := range cases {
		name := fmt.Sprintf("%d/%d/%s", tc.length, tc.size, tc.selectivity)
		rows := make([]Candidate, tc.length)
		var candidates []Candidate
		for i := range rows {
			rows[i] = Candidate{
				ID: fmt.Sprint(i), Name: fmt.Sprintf("name-%d", i), Version: fmt.Sprint(i),
				IsDeleteMarker: i%2 == 0, ArchivedAt: base.Add(time.Duration(i) * time.Microsecond), RawRowNumber: i + 1,
			}
			if tc.selectivity == "all" || (tc.selectivity == "sparse" && i%3 == 1) {
				candidates = append(candidates, rows[i])
			}
		}
		page := Page{RawRowsExamined: tc.length, Candidates: candidates, Exhausted: tc.length < MaxPageSize}
		if tc.length > 0 {
			last := rows[tc.length-1]
			page.PageEnd = &Cursor{ArchivedAt: last.ArchivedAt, Name: last.Name}
		}
		seq, err := Batches(page, tc.size)
		if err != nil {
			t.Fatal(err)
		}
		var batches []Batch
		for b := range seq {
			batches = append(batches, b)
		}
		if len(candidates) == 0 {
			if len(batches) != 0 {
				t.Errorf("%s: batches = %d, want = 0", name, len(batches))
			}
			continue
		}
		if *batches[len(batches)-1].PageEnd != *page.PageEnd {
			t.Errorf("%s: last page end = %v, want = %v", name, batches[len(batches)-1].PageEnd, page.PageEnd)
		}
		var processed []Candidate
		consumed := 0
		for _, b := range batches {
			if len(b.Candidates) == 0 || len(b.Candidates) > tc.size || b.RawRowsExamined < len(b.Candidates) {
				t.Fatalf("%s: batch of %d candidates over %d rows", name, len(b.Candidates), b.RawRowsExamined)
			}
			consumed += b.RawRowsExamined
			boundary := rows[consumed-1]
			if *b.PageEnd != (Cursor{ArchivedAt: boundary.ArchivedAt, Name: boundary.Name}) {
				t.Errorf("%s: page end = %v, want = row %d", name, b.PageEnd, consumed)
			}
			// A restart at every boundary sees every remaining candidate once.
			processed = append(processed, b.Candidates...)
			resumed := slices.Clone(processed)
			for _, c := range candidates {
				if c.RawRowNumber > consumed {
					resumed = append(resumed, c)
				}
			}
			if !slices.Equal(resumed, candidates) {
				t.Errorf("%s: restart after row %d loses or repeats candidates", name, consumed)
			}
		}
		if consumed != tc.length {
			t.Errorf("%s: rows = %d, want = %d", name, consumed, tc.length)
		}
	}
}

func TestContinuation(t *testing.T) {
	const run, gen = "0190a8f0-0000-7000-8000-000000000001", "0190A8F0-0000-7000-8000-000000000002"
	snapshot := mustTime(t, "2026-08-06T17:42:01Z")
	c, err := NewContinuation(run, gen, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	end := &Cursor{ArchivedAt: snapshot.Add(-time.Hour), Name: "a/b"}
	c, err = c.AdvanceEmptyPage(Page{RawRowsExamined: 480, PageEnd: end})
	if err != nil || *c.Cursor != *end || c.Counters.VersionsExamined != 480 {
		t.Fatalf("AdvanceEmptyPage = %+v, %v", c, err)
	}
	if _, err := c.AdvanceEmptyPage(Page{Candidates: []Candidate{{}}}); err == nil {
		t.Error("AdvanceEmptyPage with candidates succeeded")
	}
	var d Deleted
	d.Add(false, 10)
	d.Add(true, 0)
	if d.Add(false, -1) {
		t.Error("Deleted.Add accepted a negative size")
	}
	end2 := &Cursor{ArchivedAt: snapshot, Name: "c"}
	c = c.AdvanceBatch(Batch{Candidates: make([]Candidate, 3), RawRowsExamined: 5, PageEnd: end2}, d)
	want := Counters{VersionsExamined: 485, VersionsEligible: 3, ObjectVersionsDeleted: 2, DeleteMarkersDeleted: 1, BytesDeleted: 10, BatchesCompleted: 1}
	if c.Counters != want || c.Cursor != end2 {
		t.Errorf("AdvanceBatch counters = %+v, want = %+v", c.Counters, want)
	}
	c.Counters.BytesDeleted = 1<<63 - 5
	if c = c.AdvanceBatch(Batch{PageEnd: end2}, Deleted{Bytes: 10}); c.Counters.BytesDeleted != 1<<63-1 || c.Counters.BatchesCompleted != 1 {
		t.Errorf("saturated counters = %+v", c.Counters)
	}

	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	back, err := DecodeContinuation(data)
	if err != nil || back.Counters != c.Counters || *back.Cursor != *c.Cursor || !back.SnapshotAt.Equal(c.SnapshotAt) {
		t.Errorf("DecodeContinuation(%s) = %+v, %v", data, back, err)
	}
	for _, bad := range []string{
		`{}`,
		`{"continuation_version":2,"run_id":"` + run + `","generation":"` + gen + `","snapshot_at":"2026-08-06T17:42:01Z","counters":{}}`,
		`{"continuation_version":1,"run_id":"x","generation":"` + gen + `","snapshot_at":"2026-08-06T17:42:01Z","counters":{}}`,
		`{"continuation_version":1,"run_id":"` + run + `","generation":"` + gen + `","counters":{}}`,
		`{"continuation_version":1,"run_id":"` + run + `","generation":"` + gen + `","snapshot_at":"2026-08-06T17:42:01Z","counters":{"bytes_deleted":-1}}`,
		`{"continuation_version":1,"run_id":"` + run + `","generation":"` + gen + `","snapshot_at":"2026-08-06T17:42:01Z","counters":{},"batch":{}}`,
		`{"continuation_version":1,"run_id":"` + run + `","generation":"` + gen + `","snapshot_at":"2026-08-06T17:42:01Z","counters":{},"cursor":{"name":"x"}}`,
	} {
		if _, err := DecodeContinuation([]byte(bad)); !errors.Is(err, ErrInvalidContinuation) {
			t.Errorf("DecodeContinuation(%s) = %v, want ErrInvalidContinuation", bad, err)
		}
	}
}
