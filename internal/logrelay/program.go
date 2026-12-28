package logrelay

import (
	"fmt"
	"strings"
	"unicode"
)

// ProgramName is what logs show of a command: the program, quoted, without
// its arguments, which can hold passwords. It ends at the first space or
// "=", because a whole command line or a NAME=value is easily given as one
// argument.
func ProgramName(cmd []string) string {
	if len(cmd) == 0 {
		return "(no command)"
	}
	name := cmd[0]
	if i := strings.IndexFunc(name, func(r rune) bool { return r == '=' || unicode.IsSpace(r) }); i >= 0 {
		name = name[:i]
	}
	if len(name) > 200 {
		name = name[:200]
	}
	return fmt.Sprintf("%q", name)
}
