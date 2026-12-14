// Package nocloud builds an optional read-only NoCloud cloud-init seed for
// system images that support cloud-init. The seed carries vendor-data from the
// profile, user-data from the workload, and agent-built meta-data whose
// instance-id is the new instance's id. Secret values must never be placed in a
// seed (it is persisted on the rootfs and is not a secure channel), so Render
// refuses to write any seed that contains a known secret value.
package nocloud

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/savana-id/kontiner/internal/runtime"
)

// DatasourcePath is where the NoCloud datasource is mounted inside the guest.
const DatasourcePath = "/var/lib/cloud/seed/nocloud"

// ErrSecretInSeed means seed data contained a known secret value. Secrets go to
// tmpfs via the secret package, never into a cloud-init seed.
var ErrSecretInSeed = errors.New("nocloud: secret value present in seed data")

var hostnameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62})?(\.[a-z0-9]([a-z0-9-]{0,62})?)*$`)

// Seed is the content of a NoCloud datasource.
type Seed struct {
	InstanceID string // becomes meta-data instance-id; a fresh id per instance
	Hostname   string // local-hostname; optional
	VendorData []byte // from the profile
	UserData   []byte // from the workload
}

// MetaData renders the meta-data document (YAML).
func (s Seed) MetaData() string {
	var b strings.Builder
	fmt.Fprintf(&b, "instance-id: %s\n", s.InstanceID)
	if s.Hostname != "" {
		fmt.Fprintf(&b, "local-hostname: %s\n", s.Hostname)
	}
	return b.String()
}

// Render validates the seed, checks that no value in forbidden appears in any
// seed document, then writes meta-data, user-data, and vendor-data into dir as
// read-only files. dir is created at 0755 (cloud-init must read it) and should
// live on the instance's disposable rootfs. On any error nothing partial is
// left behind.
func (s Seed) Render(dir string, forbidden [][]byte) error {
	if s.InstanceID == "" {
		return errors.New("nocloud: empty instance-id")
	}
	if s.Hostname != "" && !hostnameRE.MatchString(s.Hostname) {
		return fmt.Errorf("nocloud: invalid hostname %q", s.Hostname)
	}

	meta := []byte(s.MetaData())
	docs := map[string][]byte{
		"meta-data":   meta,
		"user-data":   s.UserData,
		"vendor-data": s.VendorData,
	}
	for _, secret := range forbidden {
		if len(secret) == 0 {
			continue
		}
		for name, doc := range docs {
			if bytesContains(doc, secret) {
				return fmt.Errorf("%w: in %s", ErrSecretInSeed, name)
			}
		}
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, name := range []string{"meta-data", "user-data", "vendor-data"} {
		if err := os.WriteFile(filepath.Join(dir, name), docs[name], 0o444); err != nil {
			_ = os.RemoveAll(dir)
			return err
		}
	}
	return nil
}

// Mount returns the read-only bind mount of a host seed directory to the
// NoCloud datasource path inside the container.
func Mount(hostDir string) runtime.Mount {
	return runtime.Mount{
		Destination: DatasourcePath,
		Type:        "bind",
		Source:      hostDir,
		Options:     []string{"rbind", "ro", "nosuid", "nodev"},
	}
}

func bytesContains(haystack, needle []byte) bool {
	return strings.Contains(string(haystack), string(needle))
}
