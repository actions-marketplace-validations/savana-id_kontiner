package executor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/manifest"
)

func TestMaterialRotationReplacesFilesAtomically(t *testing.T) {
	m := instanceMaterial{dir: t.TempDir(), uid: os.Getuid(), gid: os.Getgid()}
	dir := filepath.Join(m.dir, "0")
	if err := m.mkdir(dir); err != nil {
		t.Fatal(err)
	}
	ref := []manifest.SecretMount{{Ref: "notes-config", MountPath: "/run/secrets/notes"}}
	update := func(values map[string][]byte) {
		t.Helper()
		if err := m.update(ref, api.InstanceMaterial{Secrets: map[string]map[string][]byte{"notes-config": values}}); err != nil {
			t.Fatal(err)
		}
	}
	update(map[string][]byte{"password": []byte("v1"), "obsolete": []byte("x")})
	path := filepath.Join(dir, "password")
	before, err := os.Stat(path)
	if err != nil || before.Mode().Perm() != 0o400 {
		t.Fatalf("initial file: %v %v", before, err)
	}
	update(map[string][]byte{"password": []byte("v2")})
	after, err := os.Stat(path)
	if err != nil || os.SameFile(before, after) || after.Mode().Perm() != 0o400 {
		t.Fatalf("replacement file: %v %v", after, err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "v2" {
		t.Fatalf("read replacement: %v", err)
	}
	if _, err = os.Stat(filepath.Join(dir, "obsolete")); !os.IsNotExist(err) {
		t.Fatalf("obsolete key remains: %v", err)
	}
	update(nil)
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("deleted Secret remains: %v", err)
	}
}
