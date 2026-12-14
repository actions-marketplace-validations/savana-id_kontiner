// Package secret renders workload secrets fetched from Vault into a container.
// Secrets are written only to a tmpfs directory (never the persistent disk) at
// strict permissions, or passed as environment values that are never written to
// disk at all. The Vault fetch is behind the Fetcher interface so the rendering
// logic is testable offline.
package secret

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/savana-id/kontiner/internal/runtime"
)

// Mode selects how a secret is delivered to the workload.
type Mode string

const (
	// ModeFile renders the secret as a file in the tmpfs secrets directory.
	ModeFile Mode = "file"
	// ModeEnv delivers the secret as an environment variable (never on disk).
	ModeEnv Mode = "env"
)

// Ref is a reference to one secret value to render.
type Ref struct {
	Name     string      // logical name, for diagnostics
	Path     string      // Vault path, e.g. "secret/data/app"
	Key      string      // key within the secret at Path
	Mode     Mode        // file or env
	Target   string      // file name (ModeFile) or env var name (ModeEnv)
	FileMode os.FileMode // ModeFile perms; 0 means the default 0400
}

// Fetcher retrieves a secret value by Vault path and key. The real
// implementation talks to the Vault container; tests supply a fake.
type Fetcher interface {
	Fetch(ctx context.Context, path, key string) ([]byte, error)
}

// Rendered is the result of rendering: the tmpfs directory, the relative file
// names written, and the environment values to inject into the spec.
type Rendered struct {
	Dir   string
	Files []string
	Env   map[string]string
}

// ErrEnvModeDeferred is returned for ModeEnv refs. Env injection is deferred
// until the injection path is proven not to persist secret values: the OCI
// bundle's config.json (written by runtime.WriteBundle) lands on disk, so env
// values placed there would be persisted. Until then, only file mode (to a
// tmpfs) is supported.
var ErrEnvModeDeferred = errors.New("secret: env mode is deferred; use file mode on tmpfs")

// Renderer renders secret refs using a Fetcher. When Chown is set, rendered
// files are chowned to OwnerUID/OwnerGID so a non-root application can read
// them; otherwise ownership is left as the caller's.
type Renderer struct {
	Fetcher  Fetcher
	Chown    bool
	OwnerUID int
	OwnerGID int
}

// Render fetches each file-mode ref and writes it into dir (created at 0700)
// with owner-only permissions. dir must be a dedicated per-instance tmpfs mount
// so nothing is persisted. On any error the partial contents of dir are removed
// so a failed fetch leaves no half-rendered secrets behind.
func (r Renderer) Render(ctx context.Context, dir string, refs []Ref) (Rendered, error) {
	out := Rendered{Dir: dir, Env: map[string]string{}}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Rendered{}, err
	}
	if err := r.render(ctx, dir, refs, &out); err != nil {
		// Clean partial results; dir is a dedicated per-instance tmpfs.
		_ = os.RemoveAll(dir)
		return Rendered{}, err
	}
	return out, nil
}

func (r Renderer) render(ctx context.Context, dir string, refs []Ref, out *Rendered) error {
	for _, ref := range refs {
		if ref.Target == "" {
			return fmt.Errorf("secret %q: empty target", ref.Name)
		}
		switch ref.Mode {
		case ModeEnv:
			return fmt.Errorf("secret %q: %w", ref.Name, ErrEnvModeDeferred)
		case ModeFile:
			if filepath.IsAbs(ref.Target) || filepath.Clean(ref.Target) != ref.Target || hasDotDot(ref.Target) {
				return fmt.Errorf("secret %q: unsafe target path %q", ref.Name, ref.Target)
			}
			mode := ref.FileMode
			if mode == 0 {
				mode = 0o400
			}
			if mode&0o077 != 0 {
				return fmt.Errorf("secret %q: file mode %#o grants group/other access", ref.Name, mode)
			}
			val, err := r.Fetcher.Fetch(ctx, ref.Path, ref.Key)
			if err != nil {
				return fmt.Errorf("fetch secret %q: %w", ref.Name, err)
			}
			full := filepath.Join(dir, ref.Target)
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				return err
			}
			if err := os.WriteFile(full, val, mode); err != nil {
				return err
			}
			if r.Chown {
				if err := os.Chown(full, r.OwnerUID, r.OwnerGID); err != nil {
					return fmt.Errorf("chown secret %q: %w", ref.Name, err)
				}
			}
			out.Files = append(out.Files, ref.Target)
		default:
			return fmt.Errorf("secret %q: unknown mode %q", ref.Name, ref.Mode)
		}
	}
	return nil
}

func hasDotDot(p string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(p), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// TmpfsMount returns an in-memory tmpfs mount for the secrets directory inside
// the container, so rendered secrets never touch persistent storage. sizeBytes
// caps the tmpfs; 0 leaves the kernel default.
func TmpfsMount(dest string, sizeBytes int64) runtime.Mount {
	opts := []string{"nosuid", "nodev", "noexec", "mode=0700"}
	if sizeBytes > 0 {
		opts = append(opts, fmt.Sprintf("size=%d", sizeBytes))
	}
	return runtime.Mount{Destination: dest, Type: "tmpfs", Source: "tmpfs", Options: opts}
}

// BindMount returns a read-only bind mount of a host tmpfs secrets directory
// into the container, for agents that render on the host and mount in.
func BindMount(hostDir, dest string) runtime.Mount {
	return runtime.Mount{Destination: dest, Type: "bind", Source: hostDir, Options: []string{"rbind", "ro", "nosuid", "nodev", "noexec"}}
}
