package preflight

import (
	"os"
	"os/exec"
	"strings"
)

// OSProber inspects the real host it runs on.
type OSProber struct{}

// Exists reports whether a path exists.
func (OSProber) Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// ReadFile returns the trimmed contents of a file.
func (OSProber) ReadFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// LookPath resolves an executable in PATH.
func (OSProber) LookPath(name string) (string, error) {
	return exec.LookPath(name)
}

// FSType returns the statfs magic for the filesystem containing path.
func (OSProber) FSType(path string) (int64, error) {
	return fsType(path)
}
