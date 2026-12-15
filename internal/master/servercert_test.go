package master

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAPIServerCertIssueReuseRotate(t *testing.T) {
	dir := t.TempDir()
	m, err := Bootstrap(dir)
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	c1, _, issued, err := m.APIServerCert([]string{"kontiner.lab.example", "10.0.0.5"}, now)
	if err != nil || !issued {
		t.Fatalf("first: issued=%v err=%v", issued, err)
	}
	if info, _ := os.Stat(filepath.Join(dir, "master", "pki", "api.key")); info.Mode().Perm() != 0o600 {
		t.Errorf("key mode %v", info.Mode().Perm())
	}
	c2, _, issued, _ := m.APIServerCert([]string{"kontiner.lab.example", "10.0.0.5"}, now)
	if issued || string(c1) != string(c2) {
		t.Error("valid certificate not reused")
	}
	if _, _, issued, _ := m.APIServerCert([]string{"kontiner.lab.example", "api.lab.example"}, now); !issued {
		t.Error("new hostname did not reissue")
	}
	if _, _, issued, _ := m.APIServerCert([]string{"kontiner.lab.example", "api.lab.example"}, now.Add(300*24*time.Hour)); !issued {
		t.Error("certificate past two thirds of its life not rotated")
	}
	if _, _, _, err := m.APIServerCert(nil, now); err == nil {
		t.Error("no hostnames accepted")
	}
}
