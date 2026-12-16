// Package schema validates JSON documents against a subset of JSON Schema,
// enough to describe a plugin kind's spec: type, properties, required,
// additionalProperties, items, enum, const, minimum, maximum, minLength,
// maxLength, pattern, minItems, maxItems, and description (ignored).
//
// A schema that uses any other keyword is rejected when compiled, so a
// plugin never relies on a rule that is silently not checked.
package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// Schema is a compiled schema.
type Schema struct {
	types      []string
	properties map[string]*Schema
	required   []string
	// additional: nil allows any extra property; denyExtra forbids them.
	additional *Schema
	denyExtra  bool
	items      *Schema
	enum       []any
	constant   any
	hasConst   bool
	min, max   *float64
	minLen     *int
	maxLen     *int
	minItems   *int
	maxItems   *int
	pattern    *regexp.Regexp
}

var knownTypes = map[string]bool{"object": true, "array": true, "string": true, "number": true, "integer": true, "boolean": true, "null": true}

// MaxDepth bounds how deeply schemas and documents nest.
const MaxDepth = 32

// Compile parses a schema. An empty or null raw schema accepts any object.
func Compile(raw []byte) (*Schema, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return &Schema{types: []string{"object"}}, nil
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	return compile(v, "schema", 0)
}

func compile(v any, at string, depth int) (*Schema, error) {
	if depth > MaxDepth {
		return nil, fmt.Errorf("%s: nested too deeply", at)
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: must be an object", at)
	}
	s := &Schema{}
	for key, val := range m {
		var err error
		switch key {
		case "description", "title", "$schema":
		case "type":
			err = s.setTypes(val, at)
		case "properties":
			props, ok := val.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%s.properties: must be an object", at)
			}
			s.properties = map[string]*Schema{}
			for name, p := range props {
				if s.properties[name], err = compile(p, at+".properties."+name, depth+1); err != nil {
					return nil, err
				}
			}
		case "required":
			list, ok := val.([]any)
			if !ok {
				return nil, fmt.Errorf("%s.required: must be a list of names", at)
			}
			for _, r := range list {
				name, ok := r.(string)
				if !ok {
					return nil, fmt.Errorf("%s.required: must be a list of names", at)
				}
				s.required = append(s.required, name)
			}
		case "additionalProperties":
			switch a := val.(type) {
			case bool:
				s.denyExtra = !a
			default:
				s.additional, err = compile(a, at+".additionalProperties", depth+1)
			}
		case "items":
			s.items, err = compile(val, at+".items", depth+1)
		case "enum":
			list, ok := val.([]any)
			if !ok || len(list) == 0 {
				return nil, fmt.Errorf("%s.enum: must be a non-empty list", at)
			}
			s.enum = list
		case "const":
			s.constant, s.hasConst = val, true
		case "minimum", "maximum":
			f, ok := number(val)
			if !ok {
				return nil, fmt.Errorf("%s.%s: must be a number", at, key)
			}
			if key == "minimum" {
				s.min = &f
			} else {
				s.max = &f
			}
		case "minLength", "maxLength", "minItems", "maxItems":
			n, ok := count(val)
			if !ok {
				return nil, fmt.Errorf("%s.%s: must be a non-negative integer", at, key)
			}
			switch key {
			case "minLength":
				s.minLen = &n
			case "maxLength":
				s.maxLen = &n
			case "minItems":
				s.minItems = &n
			default:
				s.maxItems = &n
			}
		case "pattern":
			p, ok := val.(string)
			if !ok {
				return nil, fmt.Errorf("%s.pattern: must be a string", at)
			}
			if s.pattern, err = regexp.Compile(p); err != nil {
				return nil, fmt.Errorf("%s.pattern: %v", at, err)
			}
		default:
			return nil, fmt.Errorf("%s: keyword %q is not supported", at, key)
		}
		if err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Schema) setTypes(v any, at string) error {
	var list []any
	switch t := v.(type) {
	case string:
		list = []any{t}
	case []any:
		list = t
	default:
		return fmt.Errorf("%s.type: must be a type name or a list of them", at)
	}
	for _, t := range list {
		name, ok := t.(string)
		if !ok || !knownTypes[name] {
			return fmt.Errorf("%s.type: unknown type %v", at, t)
		}
		s.types = append(s.types, name)
	}
	return nil
}

func number(v any) (float64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := n.Float64()
	return f, err == nil
}

func count(v any) (int, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	if err != nil || i < 0 || i > math.MaxInt32 {
		return 0, false
	}
	return int(i), true
}

// Validate checks doc (JSON) against s and returns every problem, each
// prefixed with its path (for example "spec.schedule").
func (s *Schema) Validate(doc []byte, root string) []string {
	var v any
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return []string{root + ": " + err.Error()}
	}
	var out []string
	s.check(v, root, 0, &out)
	return out
}

// ErrDepth is reported for documents nested deeper than MaxDepth.
var ErrDepth = errors.New("nested too deeply")

func (s *Schema) check(v any, at string, depth int, out *[]string) {
	add := func(format string, args ...any) { *out = append(*out, at+": "+fmt.Sprintf(format, args...)) }
	if depth > MaxDepth {
		add("%v", ErrDepth)
		return
	}
	if len(s.types) > 0 && !s.typeOK(v) {
		add("must be %s, got %s", strings.Join(s.types, " or "), typeOf(v))
		return
	}
	if s.hasConst && !equal(v, s.constant) {
		add("must be %s", show(s.constant))
	}
	if s.enum != nil {
		found := false
		for _, e := range s.enum {
			found = found || equal(v, e)
		}
		if !found {
			shown := make([]string, len(s.enum))
			for i, e := range s.enum {
				shown[i] = show(e)
			}
			add("must be one of %s", strings.Join(shown, ", "))
		}
	}
	switch t := v.(type) {
	case map[string]any:
		for _, name := range s.required {
			if _, ok := t[name]; !ok {
				*out = append(*out, at+"."+name+": is required")
			}
		}
		names := make([]string, 0, len(t))
		for name := range t {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			switch p, ok := s.properties[name]; {
			case ok:
				p.check(t[name], at+"."+name, depth+1, out)
			case s.additional != nil:
				s.additional.check(t[name], at+"."+name, depth+1, out)
			case s.denyExtra:
				*out = append(*out, at+"."+name+": is not allowed")
			}
		}
	case []any:
		if s.minItems != nil && len(t) < *s.minItems {
			add("must have at least %d items", *s.minItems)
		}
		if s.maxItems != nil && len(t) > *s.maxItems {
			add("must have at most %d items", *s.maxItems)
		}
		if s.items != nil {
			for i, item := range t {
				s.items.check(item, fmt.Sprintf("%s[%d]", at, i), depth+1, out)
			}
		}
	case string:
		n := utf8.RuneCountInString(t)
		if s.minLen != nil && n < *s.minLen {
			add("must be at least %d characters", *s.minLen)
		}
		if s.maxLen != nil && n > *s.maxLen {
			add("must be at most %d characters", *s.maxLen)
		}
		if s.pattern != nil && !s.pattern.MatchString(t) {
			add("must match %s", s.pattern)
		}
	case json.Number:
		f, _ := t.Float64()
		if s.min != nil && f < *s.min {
			add("must be at least %v", *s.min)
		}
		if s.max != nil && f > *s.max {
			add("must be at most %v", *s.max)
		}
	}
}

func (s *Schema) typeOK(v any) bool {
	got := typeOf(v)
	for _, t := range s.types {
		if t == got || t == "number" && got == "integer" {
			return true
		}
	}
	return false
}

func typeOf(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	case json.Number:
		if _, err := t.Int64(); err == nil {
			return "integer"
		}
		if f, err := t.Float64(); err == nil && f == math.Trunc(f) && !strings.ContainsAny(t.String(), ".eE") {
			return "integer"
		}
		return "number"
	}
	return "unknown"
}

func equal(a, b any) bool {
	x, _ := json.Marshal(normalize(a))
	y, _ := json.Marshal(normalize(b))
	return bytes.Equal(x, y)
}

// normalize turns numbers into float64 so 1 and 1.0 compare equal.
func normalize(v any) any {
	switch t := v.(type) {
	case json.Number:
		f, _ := t.Float64()
		return f
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = normalize(x)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[k] = normalize(x)
		}
		return out
	}
	return v
}

func show(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
