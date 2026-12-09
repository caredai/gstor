package vector

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func param(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Param
	}
	return ""
}

func TestNames(t *testing.T) {
	tests := []struct {
		name          string
		bucket, index bool
	}{
		{"abc", true, true},
		{"a.b-c", false, true},
		{"ab", false, false},
		{"-abc", false, false},
		{"abc-", false, false},
		{"ABC", false, false},
		{strings.Repeat("a", 45), true, true},
		{strings.Repeat("a", 46), true, false},
		{strings.Repeat("a", 63), true, false},
		{strings.Repeat("a", 64), false, false},
	}
	for _, tt := range tests {
		if got := ValidateBucketName(tt.name) == nil; got != tt.bucket {
			t.Errorf("ValidateBucketName(%q) ok = %v, want = %v", tt.name, got, tt.bucket)
		}
		if got := ValidateIndexName(tt.name) == nil; got != tt.index {
			t.Errorf("ValidateIndexName(%q) ok = %v, want = %v", tt.name, got, tt.index)
		}
	}
	var e *Error
	if err := ValidateIndexName(""); !errors.As(err, &e) || !e.Missing {
		t.Errorf("ValidateIndexName(\"\") = %v, want = missing", err)
	}
}

// source: src/storage/protocols/vector/limits.test.ts:4
func TestKeyLength(t *testing.T) {
	tests := []struct {
		key string
		ok  bool
	}{
		{"", false},
		{"k", true},
		{strings.Repeat("a", 1024), true},
		{strings.Repeat("a", 1025), false},
		{strings.Repeat("😀", 1024), true}, // 2048 UTF-16 units
		{strings.Repeat("😀", 1025), false},
	}
	for _, tt := range tests {
		if got := ValidateKey("keys", tt.key) == nil; got != tt.ok {
			t.Errorf("ValidateKey(%d runes) ok = %v, want = %v", len([]rune(tt.key)), got, tt.ok)
		}
	}
	if err := ValidateKeys(make([]string, 101), MaxGetKeys); err == nil || !strings.Contains(err.Error(), "between 1 and 100") {
		t.Errorf("ValidateKeys(101) = %v", err)
	}
}

func TestIndexConfig(t *testing.T) {
	ok := IndexConfig{DataType: DataTypeFloat32, Dimension: 3, DistanceMetric: Cosine}
	tests := []struct {
		name  string
		edit  func(*IndexConfig)
		param string
	}{
		{"ok", func(*IndexConfig) {}, ""},
		{"data type", func(c *IndexConfig) { c.DataType = "float16" }, "dataType"},
		{"dimension 0", func(c *IndexConfig) { c.Dimension = 0 }, "dimension"},
		{"dimension above the backend", func(c *IndexConfig) { c.Dimension = 4001 }, "dimension"},
		{"metric", func(c *IndexConfig) { c.DistanceMetric = "dot" }, "distanceMetric"},
		{"empty keys", func(c *IndexConfig) { c.NonFilterableKeys = []string{} }, "metadataConfiguration.nonFilterableMetadataKeys"},
		{"repeated keys", func(c *IndexConfig) { c.NonFilterableKeys = []string{"a", "a"} }, "metadataConfiguration.nonFilterableMetadataKeys"},
		{"eleven keys", func(c *IndexConfig) { c.NonFilterableKeys = strings.Split("a b c d e f g h i j k", " ") }, "metadataConfiguration.nonFilterableMetadataKeys"},
	}
	for _, tt := range tests {
		c := ok
		tt.edit(&c)
		if got := param(c.Validate(4000)); got != tt.param {
			t.Errorf("%s: param = %q, want = %q", tt.name, got, tt.param)
		}
	}
}

func meta(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	return m
}

// source: src/storage/protocols/vector/vector-store.test.ts:1782
func TestValidatePut(t *testing.T) {
	cfg := IndexConfig{DataType: DataTypeFloat32, Dimension: 2, DistanceMetric: Cosine, NonFilterableKeys: []string{"body"}}
	v := func(key, m string) Vector {
		var md map[string]any
		if m != "" {
			md = meta(t, m)
		}
		return Vector{Key: key, Data: []float32{1, 2}, Metadata: md}
	}
	// {"f":"…"} is 8 bytes of JSON around the value.
	pad := func(n int) string { return strings.Repeat("x", n) }
	keys := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = fmt.Sprintf(`"k%02d":1`, i)
		}
		return "{" + strings.Join(parts, ",") + "}"
	}
	tests := []struct {
		name    string
		vectors []Vector
		want    string
	}{
		{"ok", []Vector{v("a", `{"genre":"x","tags":["a",1,true]}`)}, ""},
		{"empty", nil, "between 1 and 500"},
		{"duplicate", []Vector{v("a", ""), v("a", "")}, "duplicate keys"},
		{"dimension", []Vector{{Key: "a", Data: []float32{1}}}, "1 dimensions, the index 2"},
		{"nested", []Vector{v("a", `{"o":{"x":1}}`)}, "must be a string"},
		{"null", []Vector{v("a", `{"o":null}`)}, "must be a string"},
		{"filterable 2048", []Vector{v("a", `{"f":"`+pad(2048-8)+`"}`)}, ""},
		{"filterable 2049", []Vector{v("a", `{"f":"`+pad(2049-8)+`"}`)}, "Filterable metadata must have at most 2048 bytes"},
		{"non-filterable large", []Vector{v("a", `{"body":"`+pad(30000)+`"}`)}, ""},
		{"total 40960", []Vector{v("a", `{"body":"`+pad(40960-11)+`"}`)}, ""},
		{"total 40961", []Vector{v("a", `{"body":"`+pad(40961-11)+`"}`)}, "Total metadata must have at most 40960 bytes"},
		{"50 keys", []Vector{v("a", keys(50))}, ""},
		{"51 keys", []Vector{v("a", keys(51))}, "at most 50 keys"},
		{"no key", []Vector{{Data: []float32{1, 2}}}, "vectors.key"},
	}
	for _, tt := range tests {
		err := ValidatePut(tt.vectors, cfg)
		switch {
		case tt.want == "" && err != nil:
			t.Errorf("%s: error = %v", tt.name, err)
		case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
			t.Errorf("%s: error = %v, want = %q", tt.name, err, tt.want)
		}
	}
}

func TestListSegment(t *testing.T) {
	i := func(n int) *int { return &n }
	tests := []struct {
		count, index *int
		param        string
	}{
		{nil, nil, ""},
		{i(4), i(3), ""},
		{i(4), nil, "segmentCount"},
		{nil, i(0), "segmentCount"},
		{i(4), i(4), "segmentIndex"},
		{i(17), i(0), "segmentCount"},
	}
	for _, tt := range tests {
		if got := param(ListSegment(tt.count, tt.index)); got != tt.param {
			t.Errorf("ListSegment(%v, %v) param = %q, want = %q", tt.count, tt.index, got, tt.param)
		}
	}
}

const (
	eq1 = `(metadata->$1 = $2::jsonb OR (jsonb_typeof(metadata->$1) = 'array' AND metadata->$1 @> jsonb_build_array($2::jsonb)))`
	eq3 = `(metadata->$3 = $4::jsonb OR (jsonb_typeof(metadata->$3) = 'array' AND metadata->$3 @> jsonb_build_array($4::jsonb)))`
)

// source: src/storage/protocols/vector/adapter/pgvector/filter.test.ts:27
func TestFilterSQL(t *testing.T) {
	tests := []struct {
		filter string
		sql    string
		args   []any
	}{
		{`{"category":"foo"}`, eq1, []any{"category", `"foo"`}},
		{`{"n":5}`, eq1, []any{"n", "5"}},
		{`{"active":true}`, eq1, []any{"active", "true"}},
		{`{"title":"it's"}`, eq1, []any{"title", `"it's"`}},
		{`{"a b":{"$eq":"v"}}`, eq1, []any{"a b", `"v"`}},
		{`{"x":{"$ne":"v"}}`, `(CASE WHEN jsonb_typeof(metadata->$1) = 'array' THEN NOT (metadata->$1 @> jsonb_build_array($2::jsonb)) ELSE metadata->$1 <> $2::jsonb END)`, []any{"x", `"v"`}},
		{`{"x":{"$gt":1.5}}`, `(jsonb_typeof(metadata->$1) = 'number' AND (metadata->>$1)::numeric > $2::numeric)`, []any{"x", "1.5"}},
		{`{"x":{"$gte":1,"$lt":9}}`, `((jsonb_typeof(metadata->$1) = 'number' AND (metadata->>$1)::numeric >= $2::numeric) AND (jsonb_typeof(metadata->$1) = 'number' AND (metadata->>$1)::numeric < $3::numeric))`, []any{"x", "1", "9"}},
		{`{"x":{"$in":["a",1]}}`, `(metadata->$1 = ANY($2::jsonb[]) OR EXISTS (SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(metadata->$1) = 'array' THEN metadata->$1 ELSE '[]'::jsonb END) AS elem(value) WHERE elem.value = ANY($2::jsonb[])))`, []any{"x", []string{`"a"`, "1"}}},
		{`{"x":{"$nin":[true]}}`, `(CASE WHEN jsonb_typeof(metadata->$1) = 'array' THEN NOT EXISTS (SELECT 1 FROM jsonb_array_elements(metadata->$1) AS elem(value) WHERE elem.value = ANY($2::jsonb[])) ELSE metadata->$1 <> ALL($2::jsonb[]) END)`, []any{"x", []string{"true"}}},
		{`{"x":{"$exists":true}}`, `jsonb_exists(metadata, $1)`, []any{"x"}},
		{`{"x":{"$exists":false}}`, `NOT jsonb_exists(metadata, $1)`, []any{"x"}},
		{`{"a":"1","b":"2"}`, eq1 + " AND " + eq3, []any{"a", `"1"`, "b", `"2"`}},
		{`{"$and":[{"a":"1"},{"b":"2"}]}`, "(" + eq1 + ") AND (" + eq3 + ")", []any{"a", `"1"`, "b", `"2"`}},
		{`{"$or":[{"a":"1"},{"b":"2"}]}`, "(" + eq1 + ") OR (" + eq3 + ")", []any{"a", `"1"`, "b", `"2"`}},
	}
	for _, tt := range tests {
		f, err := ParseFilter([]byte(tt.filter))
		if err != nil {
			t.Errorf("ParseFilter(%s) error = %v", tt.filter, err)
			continue
		}
		var args Args
		if got := f.SQL("metadata", &args); got != tt.sql {
			t.Errorf("SQL(%s) =\n%s\nwant =\n%s", tt.filter, got, tt.sql)
		}
		if !slices.EqualFunc(args, tt.args, func(a, b any) bool { return jsonText(a) == jsonText(b) }) {
			t.Errorf("args(%s) = %#v, want = %#v", tt.filter, args, tt.args)
		}
	}
}

// source: src/storage/protocols/vector/adapter/pgvector/filter.test.ts:190
func TestFilterErrors(t *testing.T) {
	tests := []struct{ filter, want string }{
		{`"x"`, "Filter must be an object"},
		{`{}`, "at least one clause"},
		{`{"$and":[{"a":1}],"b":1}`, "Logical operator must be the only key, got: $and, b"},
		{`{"$and":[]}`, "$and requires a non-empty array"},
		{`{"$or":{}}`, "$or requires a non-empty array"},
		{`{"$not":{"a":1}}`, `Unexpected operator "$not" at field position`},
		{`{"a":{"$regex":"x"}}`, "Unsupported field operator: $regex"},
		{`{"a":{}}`, `Empty operator object for field "a"`},
		{`{"a":{"$gt":"1"}}`, `$gt requires a number for "a"`},
		{`{"a":{"$in":[]}}`, `$in requires a non-empty array for "a"`},
		{`{"a":{"$exists":1}}`, `$exists requires a boolean for "a"`},
		{`{"a":null}`, "Unsupported filter value type: null"},
		{`{"a":[1]}`, "Unsupported filter value type: array"},
		{`{"a":{"$in":[{"x":1}]}}`, "Unsupported filter value type: object"},
		{`{"a":1e400}`, "Filter values must be finite numbers, got: 1e400"},
		{`{"a":1} x`, "valid JSON"},
	}
	for _, tt := range tests {
		_, err := ParseFilter([]byte(tt.filter))
		if err == nil || !strings.Contains(err.Error(), tt.want) || param(err) != "filter" {
			t.Errorf("ParseFilter(%s) error = %v, want = %q", tt.filter, err, tt.want)
		}
	}
}

func TestFilterKeys(t *testing.T) {
	f, err := ParseFilter([]byte(`{"$or":[{"a":1,"b":{"$exists":true}},{"$and":[{"c":"x"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := f.Keys(); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Errorf("Keys() = %v, want = [a b c]", got)
	}
}
