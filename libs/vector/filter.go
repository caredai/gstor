package vector

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
)

// Filter is a QueryVectors metadata filter: either a logical $and or $or
// of filters, or conditions on fields that must all hold.
type Filter struct {
	// Logical is "$and" or "$or" for a logical filter, with its operands.
	Logical  string
	Operands []Filter
	// Fields are the conditions of a field filter, in request order.
	Fields []Field
}

// Field is the conditions on one metadata key, which must all hold.
type Field struct {
	Key string
	Ops []Op
}

// Op is a field operator: $eq, $ne, $gt, $gte, $lt, $lte, $in, $nin or
// $exists. Value is a primitive (string, bool, json.Number), a []any of
// primitives for $in and $nin, or a bool for $exists.
type Op struct {
	Name  string
	Value any
}

func filterError(format string, args ...any) *Error {
	return invalid("filter", format, args...)
}

// ParseFilter parses a filter from its JSON encoding, keeping the order of
// its keys.
func ParseFilter(raw []byte) (Filter, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	v, err := decodeOrdered(dec)
	if err != nil {
		return Filter{}, filterError("Filter must be valid JSON")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Filter{}, filterError("Filter must be valid JSON")
	}
	return parseFilter(v)
}

// object is a JSON object with its keys in order.
type object []member

type member struct {
	key   string
	value any
}

func (o object) keys() []string {
	ks := make([]string, len(o))
	for i, m := range o {
		ks[i] = m.key
	}
	return ks
}

// decodeOrdered decodes the next JSON value: objects as object, arrays as
// []any, numbers as json.Number.
func decodeOrdered(dec *json.Decoder) (any, error) {
	t, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch d := t.(type) {
	case json.Delim:
		switch d {
		case '{':
			o := object{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				v, err := decodeOrdered(dec)
				if err != nil {
					return nil, err
				}
				o = append(o, member{key: kt.(string), value: v})
			}
			_, err := dec.Token()
			return o, err
		case '[':
			a := []any{}
			for dec.More() {
				v, err := decodeOrdered(dec)
				if err != nil {
					return nil, err
				}
				a = append(a, v)
			}
			_, err := dec.Token()
			return a, err
		}
		return nil, fmt.Errorf("unexpected %v", d)
	default:
		return t, nil
	}
}

func typeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case []any:
		return "array"
	case object:
		return "object"
	case string:
		return "string"
	case bool:
		return "boolean"
	case json.Number:
		return "number"
	}
	return fmt.Sprintf("%T", v)
}

func parseFilter(v any) (Filter, error) {
	o, ok := v.(object)
	if !ok {
		return Filter{}, filterError("Filter must be an object")
	}
	if len(o) == 0 {
		return Filter{}, filterError("Filter must contain at least one clause")
	}
	for _, m := range o {
		if m.key != "$and" && m.key != "$or" {
			continue
		}
		if len(o) != 1 {
			return Filter{}, filterError("Logical operator must be the only key, got: %s", strings.Join(o.keys(), ", "))
		}
		a, ok := m.value.([]any)
		if !ok || len(a) == 0 {
			return Filter{}, filterError("%s requires a non-empty array", m.key)
		}
		f := Filter{Logical: m.key, Operands: make([]Filter, len(a))}
		for i, e := range a {
			var err error
			if f.Operands[i], err = parseFilter(e); err != nil {
				return Filter{}, err
			}
		}
		return f, nil
	}
	f := Filter{Fields: make([]Field, 0, len(o))}
	for _, m := range o {
		if strings.HasPrefix(m.key, "$") {
			return Filter{}, filterError("Unexpected operator %q at field position", m.key)
		}
		field, err := parseField(m.key, m.value)
		if err != nil {
			return Filter{}, err
		}
		f.Fields = append(f.Fields, field)
	}
	return f, nil
}

func checkPrimitive(v any) error {
	switch x := v.(type) {
	case string, bool:
		return nil
	case json.Number:
		return checkNumber(x)
	}
	return filterError("Unsupported filter value type: %s", typeName(v))
}

func checkNumber(n json.Number) error {
	f, err := n.Float64()
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return filterError("Filter values must be finite numbers, got: %s", n.String())
	}
	return nil
}

func parseField(key string, v any) (Field, error) {
	ops, ok := v.(object)
	if !ok {
		if err := checkPrimitive(v); err != nil {
			return Field{}, err
		}
		return Field{Key: key, Ops: []Op{{Name: "$eq", Value: v}}}, nil
	}
	if len(ops) == 0 {
		return Field{}, filterError("Empty operator object for field %q", key)
	}
	f := Field{Key: key}
	for _, m := range ops {
		switch m.key {
		case "$eq", "$ne":
			if err := checkPrimitive(m.value); err != nil {
				return Field{}, err
			}
		case "$gt", "$gte", "$lt", "$lte":
			n, ok := m.value.(json.Number)
			if !ok {
				return Field{}, filterError("%s requires a number for %q", m.key, key)
			}
			if err := checkNumber(n); err != nil {
				return Field{}, err
			}
		case "$in", "$nin":
			a, ok := m.value.([]any)
			if !ok || len(a) == 0 {
				return Field{}, filterError("%s requires a non-empty array for %q", m.key, key)
			}
			for _, e := range a {
				if err := checkPrimitive(e); err != nil {
					return Field{}, err
				}
			}
		case "$exists":
			if _, ok := m.value.(bool); !ok {
				return Field{}, filterError("$exists requires a boolean for %q", key)
			}
		default:
			return Field{}, filterError("Unsupported field operator: %s", m.key)
		}
		f.Ops = append(f.Ops, Op{Name: m.key, Value: m.value})
	}
	return f, nil
}

// Keys returns every metadata key the filter names, in order, with
// repeats.
func (f Filter) Keys() []string {
	var ks []string
	for _, o := range f.Operands {
		ks = append(ks, o.Keys()...)
	}
	for _, fl := range f.Fields {
		ks = append(ks, fl.Key)
	}
	return ks
}

// Args collects the positional arguments of a statement.
type Args []any

// Add appends v and returns its placeholder.
func (a *Args) Add(v any) string {
	*a = append(*a, v)
	return "$" + strconv.Itoa(len(*a))
}

// SQL translates the filter to a condition on the jsonb column, adding
// its arguments to args. Keys are always arguments. Equality matches the
// JSON type exactly and matches an array that holds the value; a missing
// field fails every condition but $exists false.
func (f Filter) SQL(column string, args *Args) string {
	if f.Logical != "" {
		op := " AND "
		if f.Logical == "$or" {
			op = " OR "
		}
		parts := make([]string, len(f.Operands))
		for i, o := range f.Operands {
			parts[i] = "(" + o.SQL(column, args) + ")"
		}
		return strings.Join(parts, op)
	}
	parts := make([]string, len(f.Fields))
	for i, fl := range f.Fields {
		k := args.Add(fl.Key)
		conds := make([]string, len(fl.Ops))
		for j, op := range fl.Ops {
			conds[j] = op.sql(column, k, args)
		}
		if len(conds) == 1 {
			parts[i] = conds[0]
		} else {
			parts[i] = "(" + strings.Join(conds, " AND ") + ")"
		}
	}
	return strings.Join(parts, " AND ")
}

func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func jsonTexts(vs []any) []string {
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = jsonText(v)
	}
	return out
}

func (o Op) sql(column, k string, args *Args) string {
	n := column + "->" + k
	switch o.Name {
	case "$eq":
		v := args.Add(jsonText(o.Value))
		return fmt.Sprintf("(%[1]s = %[2]s::jsonb OR (jsonb_typeof(%[1]s) = 'array' AND %[1]s @> jsonb_build_array(%[2]s::jsonb)))", n, v)
	case "$ne":
		v := args.Add(jsonText(o.Value))
		return fmt.Sprintf("(CASE WHEN jsonb_typeof(%[1]s) = 'array' THEN NOT (%[1]s @> jsonb_build_array(%[2]s::jsonb)) ELSE %[1]s <> %[2]s::jsonb END)", n, v)
	case "$gt", "$gte", "$lt", "$lte":
		cmp := map[string]string{"$gt": ">", "$gte": ">=", "$lt": "<", "$lte": "<="}[o.Name]
		v := args.Add(o.Value.(json.Number).String())
		return fmt.Sprintf("(jsonb_typeof(%s) = 'number' AND (%s->>%s)::numeric %s %s::numeric)", n, column, k, cmp, v)
	case "$in":
		v := args.Add(jsonTexts(o.Value.([]any)))
		return fmt.Sprintf("(%[1]s = ANY(%[2]s::jsonb[]) OR EXISTS (SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(%[1]s) = 'array' THEN %[1]s ELSE '[]'::jsonb END) AS elem(value) WHERE elem.value = ANY(%[2]s::jsonb[])))", n, v)
	case "$nin":
		v := args.Add(jsonTexts(o.Value.([]any)))
		return fmt.Sprintf("(CASE WHEN jsonb_typeof(%[1]s) = 'array' THEN NOT EXISTS (SELECT 1 FROM jsonb_array_elements(%[1]s) AS elem(value) WHERE elem.value = ANY(%[2]s::jsonb[])) ELSE %[1]s <> ALL(%[2]s::jsonb[]) END)", n, v)
	default: // $exists
		if o.Value.(bool) {
			return fmt.Sprintf("jsonb_exists(%s, %s)", column, k)
		}
		return fmt.Sprintf("NOT jsonb_exists(%s, %s)", column, k)
	}
}
