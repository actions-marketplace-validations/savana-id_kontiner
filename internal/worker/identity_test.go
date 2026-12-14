package worker

import (
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
)

func signed(t *testing.T, authority *ca.CA, name string) (keyPEM, certPEM []byte) {
	t.Helper()
	keyPEM, csrPEM, err := GenerateCSR(name)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, err = authority.SignClientCSR(csrPEM)
	if err != nil {
		t.Fatal(err)
	}
	return keyPEM, certPEM
}

func gens(t *testing.T, dir string) []string {
	t.Helper()
	m, _ := filepath.Glob(filepath.Join(dir, "pki", "gen-*"))
	for i := range m {
		m[i] = filepath.Base(m[i])
	}
	sort.Strings(m)
	return m
}

func TestIdentityRotationKeepsPairsConsistent(t *testing.T) {
	authority, _ := ca.Generate("kontiner-ca")
	dir := t.TempDir()
	k1, c1 := signed(t, authority, "worker-a")
	if err := SaveIdentity(dir, k1, c1, authority.CertPEM()); err != nil {
		t.Fatal(err)
	}
	k2, c2 := signed(t, authority, "worker-a")
	if err := SaveIdentity(dir, k2, c2, authority.CertPEM()); err != nil {
		t.Fatal(err)
	}
	key, cert, caPEM, err := LoadIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	if string(key) != string(k2) || string(cert) != string(c2) || len(caPEM) == 0 {
		t.Error("current is not the newest identity")
	}
	if info, _ := os.Stat(filepath.Join(IdentityDir(dir), "worker.key")); info.Mode().Perm() != 0o600 {
		t.Errorf("key mode %v", info.Mode().Perm())
	}
	k3, c3 := signed(t, authority, "worker-a")
	if err := SaveIdentity(dir, k3, c3, authority.CertPEM()); err != nil {
		t.Fatal(err)
	}
	if g := gens(t, dir); len(g) != 2 || g[0] != "gen-2" || g[1] != "gen-3" {
		t.Errorf("generations = %v, want current and previous only", g)
	}
}

func TestSaveIdentityRejectsMismatchedPair(t *testing.T) {
	authority, _ := ca.Generate("kontiner-ca")
	dir := t.TempDir()
	k1, c1 := signed(t, authority, "worker-a")
	SaveIdentity(dir, k1, c1, authority.CertPEM())
	k2, _ := signed(t, authority, "worker-a")
	if err := SaveIdentity(dir, k2, c1, authority.CertPEM()); err == nil {
		t.Fatal("new key with old certificate accepted")
	}
	if key, _, _, err := LoadIdentity(dir); err != nil || string(key) != string(k1) {
		t.Error("failed save disturbed the current identity")
	}
}

// An interrupted save leaves an unfinished generation; the next save must keep
// the real previous identity, not the leftover.
func TestInterruptedSaveDoesNotEvictPrevious(t *testing.T) {
	authority, _ := ca.Generate("kontiner-ca")
	dir := t.TempDir()
	k1, c1 := signed(t, authority, "worker-a")
	SaveIdentity(dir, k1, c1, authority.CertPEM()) // gen-1 current
	os.MkdirAll(filepath.Join(dir, "pki", "gen-2"), 0o700)
	os.WriteFile(filepath.Join(dir, "pki", "gen-2", "worker.key"), []byte("partial"), 0o600)

	k3, c3 := signed(t, authority, "worker-a")
	if err := SaveIdentity(dir, k3, c3, authority.CertPEM()); err != nil {
		t.Fatal(err)
	}
	if g := gens(t, dir); len(g) != 2 || g[0] != "gen-1" || g[1] != "gen-3" {
		t.Errorf("generations = %v, want gen-1 (previous) and gen-3 (current)", g)
	}
	if _, _, _, err := LoadIdentity(dir); err != nil {
		t.Error(err)
	}
}

func TestMetricsReportCertificateExpiry(t *testing.T) {
	authority, _ := ca.Generate("kontiner-ca")
	dir := t.TempDir()
	a := Agent{Config: Config{DataDir: dir}, Layout: NewLayout(dir), State: State{NodeName: "w1"}}
	if g := a.certExpiry("w1"); len(g.Samples) != 0 {
		t.Error("expiry reported without an identity")
	}
	k, c := signed(t, authority, "w1")
	if err := SaveIdentity(dir, k, c, authority.CertPEM()); err != nil {
		t.Fatal(err)
	}
	g := a.certExpiry("w1")
	_, notAfter, _ := ca.NeedsRenewal(c, time.Now())
	if len(g.Samples) != 1 || g.Samples[0].Value != float64(notAfter.Unix()) || g.Samples[0].Labels["worker"] != "w1" {
		t.Errorf("samples = %+v", g.Samples)
	}
}
