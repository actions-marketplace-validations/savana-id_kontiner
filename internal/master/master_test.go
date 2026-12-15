package master

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBootstrapCreatesThenReusesCA(t *testing.T) {
	dir := t.TempDir()

	first, err := Bootstrap(dir)
	t.Cleanup(func() { first.Close() })
	if err != nil {
		t.Fatal(err)
	}
	if !first.CACreated {
		t.Error("first bootstrap should create the CA")
	}
	for _, f := range []string{"master/pki/ca.crt", "master/pki/ca.key"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("expected %s: %v", f, err)
		}
	}

	first.Close()
	second, err := Bootstrap(dir)
	t.Cleanup(func() { second.Close() })
	if err != nil {
		t.Fatal(err)
	}
	if second.CACreated {
		t.Error("second bootstrap should reuse the CA")
	}
	if string(second.CA.CertPEM()) != string(first.CA.CertPEM()) {
		t.Error("reused CA cert should be identical")
	}
}

func TestIssueEnrollmentTokenTTLBounds(t *testing.T) {
	m, err := Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.IssueEnrollmentToken(0); err == nil {
		t.Error("zero ttl should be rejected")
	}
	if _, err := m.IssueEnrollmentToken(MaxTokenTTL + time.Hour); err == nil {
		t.Error("ttl above the maximum should be rejected")
	}
	if _, err := m.IssueEnrollmentToken(time.Hour); err != nil {
		t.Errorf("1h ttl should be accepted: %v", err)
	}
}

func TestIssueEnrollmentTokenRedeemable(t *testing.T) {
	dir := t.TempDir()
	m, err := Bootstrap(dir)
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	token, err := m.IssueEnrollmentToken(time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// A master re-bootstrapped over the same dir can redeem the token.
	m.Close()
	m2, err := Bootstrap(dir)
	t.Cleanup(func() { m2.Close() })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m2.Tokens.Redeem(token, "worker-a"); err != nil {
		t.Errorf("redeem issued token: %v", err)
	}
}
