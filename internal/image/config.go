package image

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Config is the part of an image's configuration a container is run with.
type Config struct {
	Entrypoint []string `json:"entrypoint,omitempty"`
	Cmd        []string `json:"cmd,omitempty"`
	Env        []string `json:"env,omitempty"`
	WorkingDir string   `json:"workingDir,omitempty"`
	User       string   `json:"user,omitempty"`
}

// Args is the image's default command line: Entrypoint followed by Cmd.
func (c Config) Args() []string {
	return append(append([]string{}, c.Entrypoint...), c.Cmd...)
}

const configFile = "config.json"

// SaveConfig stores the image config next to the cached rootfs.
func (c Cache) SaveConfig(d Digest, cfg Config) error { return writeConfig(c.Dir(d), cfg) }

func writeConfig(dir string, cfg Config) error {
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, configFile), b, 0o600)
}

// Config returns the stored config of a cached image.
func (c Cache) Config(d Digest) (Config, error) {
	var cfg Config
	b, err := os.ReadFile(filepath.Join(c.Dir(d), configFile))
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return cfg, fmt.Errorf("image %s config: %w", d, err)
	}
	return cfg, nil
}
