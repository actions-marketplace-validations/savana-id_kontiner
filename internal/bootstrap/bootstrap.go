// Package bootstrap builds a workload's native bootstrap configuration: the
// environment, secrets, and files injected when an instance starts. A reusable
// profile provides the base, and each workload layers its own overrides on top.
// This is the native (non-cloud-init) path; NoCloud is a separate option.
package bootstrap

import (
	"errors"
	"fmt"
	"sort"

	"github.com/savana-id/kontiner/internal/secret"
)

// ErrDuplicate means a single layer defined two secrets with the same
// (mode, target) or two files with the same path.
var ErrDuplicate = errors.New("bootstrap: duplicate entry within a layer")

// File is a static (non-secret) file rendered into the instance.
type File struct {
	Path string // destination path inside the container
	Data []byte // contents
	Mode uint32 // permissions; 0 means 0444
}

// Config is a bootstrap layer: a profile or a workload override.
type Config struct {
	Env     map[string]string
	Secrets []secret.Ref
	Files   []File
	Command []string // entrypoint/args; an override replaces it entirely when set
}

// secretKey distinguishes a file named X from an env var named X, so they never
// overwrite each other during a merge.
func secretKey(s secret.Ref) string { return string(s.Mode) + "\x00" + s.Target }

// Merge layers override on top of base and returns the effective config.
// Precedence:
//   - Env: union; an override key replaces the base value.
//   - Secrets: keyed by (mode, target); an override replaces a base ref with the
//     same key and appends new ones.
//   - Files: keyed by Path; same replace-or-append rule.
//   - Command: the override replaces the base command when it is non-empty.
//
// A single layer may not define the same (mode, target) secret or the same file
// path twice: that returns ErrDuplicate. Inputs are not mutated; Secrets and
// Files come back sorted by key for a deterministic spec.
func Merge(base, override Config) (Config, error) {
	out := Config{Env: map[string]string{}}

	for k, v := range base.Env {
		out.Env[k] = v
	}
	for k, v := range override.Env {
		out.Env[k] = v
	}

	secretsByKey := map[string]secret.Ref{}
	for _, layer := range [][]secret.Ref{base.Secrets, override.Secrets} {
		seen := map[string]bool{}
		for _, s := range layer {
			k := secretKey(s)
			if seen[k] {
				return Config{}, fmt.Errorf("%w: secret %s/%s", ErrDuplicate, s.Mode, s.Target)
			}
			seen[k] = true
			secretsByKey[k] = s
		}
	}
	for _, s := range sortedSecrets(secretsByKey) {
		out.Secrets = append(out.Secrets, s)
	}

	filesByPath := map[string]File{}
	for _, layer := range [][]File{base.Files, override.Files} {
		seen := map[string]bool{}
		for _, f := range layer {
			if seen[f.Path] {
				return Config{}, fmt.Errorf("%w: file %s", ErrDuplicate, f.Path)
			}
			seen[f.Path] = true
			filesByPath[f.Path] = f
		}
	}
	for _, f := range sortedFiles(filesByPath) {
		out.Files = append(out.Files, f)
	}

	if len(override.Command) > 0 {
		out.Command = append([]string(nil), override.Command...)
	} else if len(base.Command) > 0 {
		out.Command = append([]string(nil), base.Command...)
	}

	return out, nil
}

func sortedSecrets(m map[string]secret.Ref) []secret.Ref {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]secret.Ref, 0, len(keys))
	for _, k := range keys {
		out = append(out, m[k])
	}
	return out
}

func sortedFiles(m map[string]File) []File {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]File, 0, len(keys))
	for _, k := range keys {
		out = append(out, m[k])
	}
	return out
}
