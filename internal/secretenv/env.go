package secretenv

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
)

const Command = "__kontiner_secret_env"
const Limit = 1 << 20

var nameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func Merge(base []string, sets ...map[string][]byte) ([]string, error) {
	seen := map[string]bool{}
	for _, item := range base {
		key, _, _ := strings.Cut(item, "=")
		seen[key] = true
	}
	var extra []string
	size := 0
	for _, set := range sets {
		for key, value := range set {
			if !nameRE.MatchString(key) || strings.ContainsRune(string(value), 0) {
				return nil, errors.New("Secret contains an invalid environment entry")
			}
			if seen[key] {
				return nil, fmt.Errorf("duplicate Secret environment key %q", key)
			}
			// Linux limits the size of each environment entry separately.
			if len(key)+len(value)+2 > 128<<10 {
				return nil, errors.New("Secret environment entry is too large")
			}
			size += len(key) + len(value) + 2
			if size > 256<<10 {
				return nil, errors.New("Secret environment is too large")
			}
			seen[key] = true
			extra = append(extra, key+"="+string(value))
		}
	}
	return extra, nil
}

// Run decodes an inherited anonymous pipe and replaces the helper with the
// application. No values pass through argv, the OCI bundle, or the filesystem.
func Run(args []string) error {
	if len(args) == 0 {
		return errors.New("application command is missing")
	}
	f := os.NewFile(3, "secret-env")
	if f == nil {
		return errors.New("secret environment pipe is missing")
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, Limit+1))
	if err != nil || len(raw) > Limit {
		return errors.New("cannot read secret environment")
	}
	var extra []string
	if json.Unmarshal(raw, &extra) != nil {
		return errors.New("invalid secret environment")
	}
	if err = f.Close(); err != nil {
		return errors.New("cannot close secret environment pipe")
	}
	binary, err := exec.LookPath(args[0])
	if err != nil {
		return errors.New("application command is unavailable")
	}
	if err = syscall.Exec(binary, args, append(os.Environ(), extra...)); err != nil {
		return errors.New("cannot start application")
	}
	return nil
}
