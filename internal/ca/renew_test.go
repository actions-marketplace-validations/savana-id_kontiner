package ca

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"testing"
	"time"
)

func csrFor(t *testing.T, cn string, key *ecdsa.PrivateKey) []byte {
	t.Helper()
	if key == nil {
		var err error
		if key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
			t.Fatal(err)
		}
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: cn}}, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

// enrolled returns a worker key and its CA-signed client certificate.
func enrolled(t *testing.T, authority *CA, cn string) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	cert, err := authority.SignClientCSR(csrFor(t, cn, key))
	if err != nil {
		t.Fatal(err)
	}
	return key, cert
}

func TestSignRenewalRotatesKey(t *testing.T) {
	authority, _ := Generate("kontiner-ca")
	_, cur := enrolled(t, authority, "worker-a")
	newPEM, cn, err := authority.SignRenewal(cur, csrFor(t, "worker-a", nil), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if cn != "worker-a" {
		t.Errorf("cn = %q", cn)
	}
	nc := parseCert(t, newPEM)
	if nc.Subject.CommonName != "worker-a" || nc.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth {
		t.Errorf("renewed cert: %+v", nc.Subject)
	}
}

func TestSignRenewalDenials(t *testing.T) {
	authority, _ := Generate("kontiner-ca")
	other, _ := Generate("other-ca")
	key, cur := enrolled(t, authority, "worker-a")
	_, foreign := enrolled(t, other, "worker-a")
	server, _, _ := authority.IssueServer("api", []string{"api"}, nil)

	cases := map[string]struct {
		presented, csr []byte
		at             time.Time
	}{
		"other CA":           {foreign, csrFor(t, "worker-a", nil), time.Now()},
		"another identity":   {cur, csrFor(t, "worker-b", nil), time.Now()},
		"same key":           {cur, csrFor(t, "worker-a", key), time.Now()},
		"expired":            {cur, csrFor(t, "worker-a", nil), time.Now().Add(2 * 365 * 24 * time.Hour)},
		"server certificate": {server, csrFor(t, "api", nil), time.Now()},
	}
	for name, c := range cases {
		if _, _, err := authority.SignRenewal(c.presented, c.csr, c.at); !errors.Is(err, ErrRenewalDenied) {
			t.Errorf("%s: err = %v, want ErrRenewalDenied", name, err)
		}
	}
	if _, _, err := authority.SignRenewal(cur, []byte("junk"), time.Now()); err == nil {
		t.Error("junk CSR accepted")
	}
}

func TestNeedsRenewal(t *testing.T) {
	authority, _ := Generate("kontiner-ca")
	_, cur := enrolled(t, authority, "worker-a")
	c := parseCert(t, cur)
	life := c.NotAfter.Sub(c.NotBefore)
	due, exp, err := NeedsRenewal(cur, c.NotBefore.Add(life/2))
	if err != nil || due || !exp.Equal(c.NotAfter) {
		t.Errorf("half-life: due=%v exp=%v err=%v", due, exp, err)
	}
	if due, _, _ := NeedsRenewal(cur, c.NotBefore.Add(life*3/4)); !due {
		t.Error("not due at three quarters of lifetime")
	}
}

// A CSR cannot claim a role through its subject: enrollment always yields a
// worker certificate.
func TestSignClientCSRIgnoresRequestedRole(t *testing.T) {
	authority, _ := Generate("kontiner-ca")
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "evil", Organization: []string{RoleOperator}, OrganizationalUnit: []string{"admin"}},
	}, key)
	certPEM, err := authority.SignClientCSR(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
	if err != nil {
		t.Fatal(err)
	}
	c := parseCert(t, certPEM)
	if RoleOf(c) != RoleWorker || len(c.Subject.OrganizationalUnit) != 0 || c.Subject.CommonName != "evil" {
		t.Errorf("subject = %+v, want worker role only", c.Subject)
	}
}

// Renewal keeps the presented role and ignores the CSR's.
func TestRenewalKeepsRole(t *testing.T) {
	authority, _ := Generate("kontiner-ca")
	cur, _, err := authority.IssueClient("prom", RoleMonitoring)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "prom", Organization: []string{RoleOperator}}}, key)
	renewed, _, err := authority.SignRenewal(cur, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if r := RoleOf(parseCert(t, renewed)); r != RoleMonitoring {
		t.Errorf("renewed role = %q, want monitoring", r)
	}
	if _, _, err := authority.IssueClient("x", "kontiner:admins"); err == nil {
		t.Error("unknown role issued")
	}
}

func TestRoleOf(t *testing.T) {
	for orgs, want := range map[string]string{"": "", RoleWorker: RoleWorker, "other": ""} {
		c := &x509.Certificate{}
		if orgs != "" {
			c.Subject.Organization = []string{orgs}
		}
		if got := RoleOf(c); got != want {
			t.Errorf("RoleOf(%q) = %q", orgs, got)
		}
	}
	two := &x509.Certificate{Subject: pkix.Name{Organization: []string{RoleWorker, RoleOperator}}}
	if RoleOf(two) != "" {
		t.Error("two roles accepted")
	}
}
