package ca

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestGenerateAndIssue(t *testing.T) {
	authority, err := Generate("kontiner-ca")
	if err != nil {
		t.Fatal(err)
	}
	if !authority.Cert.IsCA {
		t.Error("CA cert should have IsCA set")
	}

	roots := x509.NewCertPool()
	roots.AddCert(authority.Cert)

	// Server cert verifies for ServerAuth.
	srvCertPEM, srvKeyPEM, err := authority.IssueServer("api", []string{"kontiner.lab.example"}, []net.IP{net.ParseIP("10.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	srv := parseCert(t, srvCertPEM)
	if _, err := srv.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		t.Errorf("server cert should verify: %v", err)
	}
	if len(srv.DNSNames) != 1 || srv.DNSNames[0] != "kontiner.lab.example" {
		t.Errorf("server DNS names = %v", srv.DNSNames)
	}
	// It must NOT be valid for client auth.
	if _, err := srv.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err == nil {
		t.Error("server cert should not verify for client auth")
	}
	if !keyMatchesCert(t, srvCertPEM, srvKeyPEM) {
		t.Error("server key does not match its certificate")
	}

	// Client cert verifies for ClientAuth with the expected CN.
	cliCertPEM, _, err := authority.IssueClient("worker-a", RoleWorker)
	if err != nil {
		t.Fatal(err)
	}
	cli := parseCert(t, cliCertPEM)
	if cli.Subject.CommonName != "worker-a" {
		t.Errorf("client CN = %q, want worker-a", cli.Subject.CommonName)
	}
	if _, err := cli.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Errorf("client cert should verify: %v", err)
	}
}

func TestLoadRoundTrip(t *testing.T) {
	authority, err := Generate("kontiner-ca")
	if err != nil {
		t.Fatal(err)
	}
	keyPEM, err := authority.KeyPEM()
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(authority.CertPEM(), keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	// The loaded CA can still issue certs that verify against the original.
	roots := x509.NewCertPool()
	roots.AddCert(authority.Cert)
	certPEM, _, err := loaded.IssueClient("worker-b", RoleWorker)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseCert(t, certPEM).Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Errorf("cert from loaded CA should verify against original: %v", err)
	}
}

func TestSaveLoadFrom(t *testing.T) {
	dir := t.TempDir()
	if _, ok, _ := LoadFrom(dir); ok {
		t.Fatal("empty dir should report no CA")
	}
	authority, err := Generate("kontiner-ca")
	if err != nil {
		t.Fatal(err)
	}
	if err := authority.SaveTo(dir); err != nil {
		t.Fatal(err)
	}
	loaded, ok, err := LoadFrom(dir)
	if err != nil || !ok {
		t.Fatalf("LoadFrom: ok=%v err=%v", ok, err)
	}
	if string(loaded.CertPEM()) != string(authority.CertPEM()) {
		t.Error("loaded CA cert differs from saved")
	}
}

func TestSignClientCSR(t *testing.T) {
	authority, err := Generate("kontiner-ca")
	if err != nil {
		t.Fatal(err)
	}

	// Worker generates its own key and CSR; the key never leaves the worker.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "worker-a"},
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	csrPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})

	certPEM, err := authority.SignClientCSR(csrPEM)
	if err != nil {
		t.Fatal(err)
	}
	cert := parseCert(t, certPEM)
	if cert.Subject.CommonName != "worker-a" {
		t.Errorf("CN = %q, want worker-a", cert.Subject.CommonName)
	}
	if !key.PublicKey.Equal(cert.PublicKey) {
		t.Error("signed cert public key should match the worker's key")
	}
	roots := x509.NewCertPool()
	roots.AddCert(authority.Cert)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Errorf("signed client cert should verify: %v", err)
	}

	if _, err := authority.SignClientCSR([]byte("not a csr")); err == nil {
		t.Error("invalid CSR PEM should error")
	}

	// VerifyCSR returns the CN for a good CSR and rejects a tampered one.
	cn, err := VerifyCSR(csrPEM)
	if err != nil || cn != "worker-a" {
		t.Errorf("VerifyCSR = %q, %v; want worker-a", cn, err)
	}
	tampered := tamperCSR(t, csrPEM)
	if _, err := VerifyCSR(tampered); err == nil {
		t.Error("tampered CSR should fail signature verification")
	}
	if _, err := VerifyCSR([]byte("nope")); err == nil {
		t.Error("non-CSR PEM should error")
	}
}

// tamperCSR flips a byte in the CSR's public-key/subject area so its signature
// no longer matches, while keeping it parseable PEM.
func tamperCSR(t *testing.T, csrPEM []byte) []byte {
	t.Helper()
	b, _ := pem.Decode(csrPEM)
	if b == nil {
		t.Fatal("bad CSR PEM")
	}
	der := append([]byte(nil), b.Bytes...)
	der[20] ^= 0xff // corrupt a byte inside the TBS, breaking the signature
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

func parseCert(t *testing.T, certPEM []byte) *x509.Certificate {
	t.Helper()
	b, _ := pem.Decode(certPEM)
	if b == nil {
		t.Fatal("bad cert PEM")
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func keyMatchesCert(t *testing.T, certPEM, keyPEM []byte) bool {
	t.Helper()
	cb, _ := pem.Decode(certPEM)
	kb, _ := pem.Decode(keyPEM)
	if cb == nil || kb == nil {
		t.Fatal("bad PEM")
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.ParseECPrivateKey(kb.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return key.PublicKey.Equal(cert.PublicKey)
}

func TestIssueClientForValidity(t *testing.T) {
	c, err := Generate("test")
	if err != nil {
		t.Fatal(err)
	}
	certPEM, _, err := c.IssueClientFor("ci", RoleDeployer, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := pem.Decode(certPEM)
	cert, _ := x509.ParseCertificate(b.Bytes)
	if life := cert.NotAfter.Sub(cert.NotBefore); life != 30*24*time.Hour {
		t.Errorf("lifetime = %s", life)
	}
	for _, d := range []time.Duration{time.Minute, MaxClientValidity + time.Hour} {
		if _, _, err := c.IssueClientFor("ci", RoleDeployer, d); err == nil {
			t.Errorf("validity %s accepted", d)
		}
	}
}

func TestBoxScope(t *testing.T) {
	c, err := Generate("test")
	if err != nil {
		t.Fatal(err)
	}
	certPEM, _, err := c.IssueClientFor("ci", RoleDeployer, time.Hour, "web", "api")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := pem.Decode(certPEM)
	cert, _ := x509.ParseCertificate(b.Bytes)
	if boxes, ok := BoxScope(cert); !ok || strings.Join(boxes, ",") != "web,api" {
		t.Errorf("scope = %v %v", boxes, ok)
	}
	unscoped, _, _ := c.IssueClientFor("ci", RoleDeployer, time.Hour)
	b, _ = pem.Decode(unscoped)
	cert, _ = x509.ParseCertificate(b.Bytes)
	if boxes, ok := BoxScope(cert); !ok || boxes != nil {
		t.Errorf("unscoped = %v %v", boxes, ok)
	}
	for _, raw := range []string{"kontiner://box/Web", "kontiner://node/web", "kontiner://box/web?x=1", "kontiner://box/"} {
		u, _ := url.Parse(raw)
		if _, ok := BoxScope(&x509.Certificate{URIs: []*url.URL{u}}); ok {
			t.Errorf("malformed scope %s accepted", raw)
		}
	}
}
