package logrelay

import (
	"strings"
	"testing"
)

func TestProgramNameHidesArguments(t *testing.T) {
	const password = "dummy-Passw0rd"
	for want, cmd := range map[string][]string{
		`"mysql"`:        {"mysql", "-p" + password},
		`"/bin/sh"`:      {"/bin/sh", "-c", "PGPASSWORD=" + password + " psql"},
		`"psql"`:         {"psql postgres://app:" + password + "@db/app"}, // a whole line in quotes
		`"PGPASSWORD"`:   {"PGPASSWORD=" + password, "psql"},
		`"tab"`:          {"tab\t" + password},
		`"line"`:         {"line\n" + password},
		`"\x1b[2J"`:      {"\x1b[2J"}, // nothing that acts on a terminal
		`"(no command)"`: nil,
		`""`:             {""},
	} {
		got := ProgramName(cmd)
		if cmd == nil {
			got = `"` + got + `"`
		}
		if got != want || strings.Contains(got, password) {
			t.Errorf("ProgramName(%q) = %s, want %s", cmd, got, want)
		}
	}
	if got := ProgramName([]string{strings.Repeat("x", 5000)}); len(got) > 250 {
		t.Errorf("a long name takes %d bytes", len(got))
	}
}
