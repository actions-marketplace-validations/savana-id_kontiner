package master

import (
	"bytes"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/sdk"
)

func TestEnsurePortalIdentity(t *testing.T) {
	m, err := Bootstrap(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	const day = 24 * time.Hour
	now := time.Now()
	read := func() []byte {
		t.Helper()
		v, err := m.SecretValues(PortalBox, PortalIdentitySecret)
		if err != nil {
			t.Fatal(err)
		}
		return v["client.crt"]
	}
	ensure := func(name string, at time.Time, want bool) {
		t.Helper()
		notAfter, issued, err := m.EnsurePortalIdentity(at)
		if err != nil || issued != want || !notAfter.Equal(parseCert(read()).NotAfter) {
			t.Fatalf("%s: issued %v until %v, %v", name, issued, notAfter, err)
		}
	}
	ensure("first", now, true)
	cert := read()
	ensure("again", now, false)
	ensure("61 days before the end", parseCert(cert).NotAfter.Add(-61*day), false)
	if !bytes.Equal(read(), cert) {
		t.Fatal("replaced a certificate that works")
	}
	ensure("60 days before the end", parseCert(cert).NotAfter.Add(-60*day), true)

	put := func(root []byte, name, role string) {
		t.Helper()
		c, k, err := m.CA.IssueClientFor(name, role, ca.MaxClientValidity)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.PutSecret(PortalBox, PortalIdentitySecret, "", sdk.SecretUpdate{Values: map[string][]byte{"ca.crt": root, "client.crt": c, "client.key": k}}); err != nil {
			t.Fatal(err)
		}
	}
	put(m.CA.CertPEM(), "portal-deploy", ca.RoleDeployer)
	ensure("another identity", now, true)
	put(m.CA.CertPEM(), PortalIdentity, ca.RoleDeployer)
	ensure("another role", now, true)
	put([]byte("another CA"), PortalIdentity, ca.RoleOperator)
	ensure("another CA", now, true)
	put(m.CA.CertPEM(), PortalIdentity, ca.RoleOperator)
	ensure("made by hand, but good", now, false)

	// Revoked: replaced, but not by one that the same record revokes.
	cert = read()
	r, err := RevokeName(m.KV, PortalIdentity, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	m.revocations.loaded = time.Time{}
	if _, _, err := m.EnsurePortalIdentity(time.Now()); time.Now().Before(r.IssuedFrom()) && (err == nil || !bytes.Equal(read(), cert)) {
		t.Errorf("stored a revoked certificate: %v", err)
	}
	time.Sleep(time.Until(r.IssuedFrom()))
	if _, _, err := m.EnsurePortalIdentity(time.Now()); err != nil || bytes.Equal(read(), cert) {
		t.Errorf("a revoked certificate stayed: %v", err)
	}
}
