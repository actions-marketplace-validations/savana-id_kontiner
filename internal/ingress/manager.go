package ingress

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// Validator checks a candidate NGINX config before it is activated. The real
// implementation runs `nginx -t`; tests supply a fake.
type Validator interface {
	Check(ctx context.Context, configText string) error
}

// Manager coalesces config changes, validates each candidate, and activates it
// only if validation passes — otherwise the previously active config stays live.
// It tracks the generation of the active config so the controller can tell when
// a worker's ingress has applied a given config.
type Manager struct {
	validator Validator
	active    string
	gen       uint64
}

// NewManager returns a manager using v to validate candidates.
func NewManager(v Validator) *Manager {
	return &Manager{validator: v}
}

// Apply validates candidate and, on success, makes it the active config and
// bumps the generation, returning the new generation. On validation failure the
// active config is unchanged and the error is returned, so a bad update never
// replaces a working config.
func (m *Manager) Apply(ctx context.Context, candidate string) (uint64, error) {
	if m.validator != nil {
		if err := m.validator.Check(ctx, candidate); err != nil {
			return m.gen, fmt.Errorf("ingress: candidate rejected, keeping active config: %w", err)
		}
	}
	m.active = candidate
	m.gen++
	return m.gen, nil
}

// Active returns the active config and its generation.
func (m *Manager) Active() (string, uint64) {
	return m.active, m.gen
}

// Acknowledged reports whether a serving ingress that has applied appliedGen has
// caught up to desiredGen. The controller uses it for planned operations: an old
// endpoint must not be reused until the proxy has applied a config that removed
// it (appliedGen >= the generation that dropped it).
func Acknowledged(desiredGen, appliedGen uint64) bool {
	return appliedGen >= desiredGen
}

// NginxValidator validates a config with `nginx -t` against a temp file. Run is
// injectable for tests; when nil it executes nginx directly.
type NginxValidator struct {
	Binary string
	Run    func(ctx context.Context, name string, args []string) error
}

func (v NginxValidator) binary() string {
	if v.Binary == "" {
		return "nginx"
	}
	return v.Binary
}

// Check writes configText to a temp file and runs `nginx -t -c <file>`.
func (v NginxValidator) Check(ctx context.Context, configText string) error {
	dir, err := os.MkdirTemp("", "nginx-check-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	cfg := filepath.Join(dir, "nginx.conf")
	if err := os.WriteFile(cfg, []byte(configText), 0o600); err != nil {
		return err
	}
	args := []string{"-t", "-c", cfg}
	if v.Run != nil {
		return v.Run(ctx, v.binary(), args)
	}
	cmd := exec.CommandContext(ctx, v.binary(), args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
