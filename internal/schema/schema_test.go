package schema

import (
	"strings"
	"testing"
)

const backup = `{
  "type": "object",
  "required": ["volume", "schedule"],
  "additionalProperties": false,
  "properties": {
    "volume":   {"type": "string", "pattern": "^[a-z0-9-]+$", "maxLength": 63},
    "schedule": {"type": "string", "minLength": 1},
    "keep":     {"type": "integer", "minimum": 1, "maximum": 100},
    "mode":     {"enum": ["full", "incremental"]},
    "targets":  {"type": "array", "minItems": 1, "items": {"type": "string"}},
    "labels":   {"type": "object", "additionalProperties": {"type": "string"}}
  }
}`

func TestValidate(t *testing.T) {
	s, err := Compile([]byte(backup))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		doc  string
		want []string // substrings, one per expected problem
	}{
		{`{"volume": "data", "schedule": "0 2 * * *", "keep": 7, "mode": "full", "targets": ["s3"], "labels": {"a": "b"}}`, nil},
		{`{"volume": "data"}`, []string{"spec.schedule: is required"}},
		{`{"volume": "Data!", "schedule": "x"}`, []string{"spec.volume: must match"}},
		{`{"volume": "d", "schedule": "x", "keep": 0}`, []string{"spec.keep: must be at least 1"}},
		{`{"volume": "d", "schedule": "x", "keep": 1.5}`, []string{"spec.keep: must be integer, got number"}},
		{`{"volume": "d", "schedule": "x", "mode": "daily"}`, []string{`spec.mode: must be one of "full", "incremental"`}},
		{`{"volume": "d", "schedule": "x", "targets": []}`, []string{"spec.targets: must have at least 1 items"}},
		{`{"volume": "d", "schedule": "x", "targets": [1]}`, []string{"spec.targets[0]: must be string"}},
		{`{"volume": "d", "schedule": "x", "labels": {"a": 1}}`, []string{"spec.labels.a: must be string"}},
		{`{"volume": "d", "schedule": "x", "extra": true}`, []string{"spec.extra: is not allowed"}},
		{`"text"`, []string{"spec: must be object, got string"}},
	} {
		got := s.Validate([]byte(c.doc), "spec")
		if len(got) != len(c.want) {
			t.Errorf("%s: got %q, want %d problem(s)", c.doc, got, len(c.want))
			continue
		}
		for i, w := range c.want {
			if !strings.Contains(got[i], w) {
				t.Errorf("%s: got %q, want %q", c.doc, got[i], w)
			}
		}
	}
}

func TestCompileRejects(t *testing.T) {
	for _, raw := range []string{
		`{"type": "object", "oneOf": []}`,
		`{"type": "thing"}`,
		`{"pattern": "("}`,
		`{"minLength": -1}`,
		`[]`,
	} {
		if _, err := Compile([]byte(raw)); err == nil {
			t.Errorf("%s compiled", raw)
		}
	}
	s, err := Compile(nil)
	if err != nil {
		t.Fatal(err)
	}
	if p := s.Validate([]byte(`{"any": 1}`), "spec"); len(p) != 0 {
		t.Errorf("empty schema: %q", p)
	}
	if p := s.Validate([]byte(`[1]`), "spec"); len(p) != 1 {
		t.Errorf("empty schema accepted a list: %q", p)
	}
}
