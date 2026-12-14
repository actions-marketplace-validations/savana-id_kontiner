package version

import (
	"errors"
	"testing"
)

func TestParse(t *testing.T) {
	for in, want := range map[string]V{
		"1.2.3":        {1, 2, 3, ""},
		"v0.10.0":      {0, 10, 0, ""},
		"1.2.3-rc.1":   {1, 2, 3, "-rc.1"},
		"1.2.3+build5": {1, 2, 3, "+build5"},
	} {
		got, err := Parse(in)
		if err != nil || got != want {
			t.Errorf("Parse(%q) = %+v, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "1.2", "1.2.3.4", "1.x.3", "01.2.3", "-1.2.3"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q) accepted", bad)
		}
	}
	if _, err := Parse(Version); err != nil {
		t.Errorf("build version %q does not parse: %v", Version, err)
	}
}

func TestCheckSkew(t *testing.T) {
	ok := [][2]string{{"1.4.0", "1.4.9"}, {"1.4.0", "1.3.0"}, {"1.4.2", "1.4.0-rc.1"}}
	bad := [][2]string{{"1.4.0", "1.5.0"}, {"1.4.0", "1.2.0"}, {"1.4.0", "2.4.0"}, {"2.0.0", "1.9.0"}, {"1.4.0", "dev"}}
	for _, c := range ok {
		if err := CheckSkew(c[0], c[1]); err != nil {
			t.Errorf("master %s worker %s: %v", c[0], c[1], err)
		}
	}
	for _, c := range bad {
		if err := CheckSkew(c[0], c[1]); !errors.Is(err, ErrIncompatible) {
			t.Errorf("master %s worker %s accepted", c[0], c[1])
		}
	}
}
