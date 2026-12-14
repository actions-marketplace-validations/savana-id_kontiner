package nocloud

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMetaData(t *testing.T) {
	s := Seed{InstanceID: "inst-abc", Hostname: "notes-0"}
	md := s.MetaData()
	if !strings.Contains(md, "instance-id: inst-abc") || !strings.Contains(md, "local-hostname: notes-0") {
		t.Errorf("meta-data = %q", md)
	}
	// Hostname omitted when empty.
	if strings.Contains(Seed{InstanceID: "x"}.MetaData(), "local-hostname") {
		t.Error("empty hostname should be omitted")
	}
}

func TestRenderWritesReadOnlySeed(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "seed")
	s := Seed{
		InstanceID: "inst-abc",
		Hostname:   "notes-0",
		VendorData: []byte("#cloud-config\nruncmd: [echo vendor]\n"),
		UserData:   []byte("#cloud-config\nruncmd: [echo user]\n"),
	}
	if err := s.Render(dir, nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"meta-data", "user-data", "vendor-data"} {
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if fi.Mode().Perm() != 0o444 {
			t.Errorf("%s perms = %v, want 0444", name, fi.Mode().Perm())
		}
	}
	b, _ := os.ReadFile(filepath.Join(dir, "user-data"))
	if !strings.Contains(string(b), "echo user") {
		t.Errorf("user-data = %q", b)
	}
}

func TestRenderRejectsSecretInSeed(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "seed")
	s := Seed{
		InstanceID: "inst-abc",
		UserData:   []byte("password: hunter2\n"),
	}
	err := s.Render(dir, [][]byte{[]byte("hunter2")})
	if !errors.Is(err, ErrSecretInSeed) {
		t.Fatalf("err = %v, want ErrSecretInSeed", err)
	}
	if _, statErr := os.Stat(dir); !os.IsNotExist(statErr) {
		t.Error("a rejected seed must not be written")
	}
}

func TestRenderValidation(t *testing.T) {
	if err := (Seed{}).Render(t.TempDir(), nil); err == nil {
		t.Error("empty instance-id should fail")
	}
	if err := (Seed{InstanceID: "x", Hostname: "Bad Host"}).Render(t.TempDir(), nil); err == nil {
		t.Error("invalid hostname should fail")
	}
}

func TestMount(t *testing.T) {
	m := Mount("/var/lib/kontiner/instances/i1/seed")
	if m.Destination != DatasourcePath || m.Type != "bind" {
		t.Errorf("mount = %+v", m)
	}
	ro := false
	for _, o := range m.Options {
		if o == "ro" {
			ro = true
		}
	}
	if !ro {
		t.Error("seed mount must be read-only")
	}
}
