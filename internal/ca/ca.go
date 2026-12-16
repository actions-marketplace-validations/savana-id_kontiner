// Package ca is the Kontiner cluster PKI: a self-signed certificate authority
// that issues the API server certificate and worker client certificates for
// mutual TLS. The CA is created once at master bootstrap and persisted.
package ca

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	caValidity   = 10 * 365 * 24 * time.Hour
	leafValidity = 365 * 24 * time.Hour
	caCertFile   = "ca.crt"
	caKeyFile    = "ca.key"
)

// CA is a certificate authority: its certificate and signing key.
type CA struct {
	Cert *x509.Certificate
	der  []byte
	key  *ecdsa.PrivateKey
}

// Generate creates a new self-signed CA with the given common name.
func Generate(commonName string) (*CA, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	now := time.Now().Add(-time.Minute)
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             now,
		NotAfter:              now.Add(caValidity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &CA{Cert: cert, der: der, key: key}, nil
}

// CertPEM returns the CA certificate in PEM form.
func (c *CA) CertPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.der})
}

// KeyPEM returns the CA private key in PEM (SEC1 EC) form.
func (c *CA) KeyPEM() ([]byte, error) {
	b, err := x509.MarshalECPrivateKey(c.key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: b}), nil
}

// Load reconstructs a CA from its certificate and key PEM.
func Load(certPEM, keyPEM []byte) (*CA, error) {
	cb, _ := pem.Decode(certPEM)
	if cb == nil || cb.Type != "CERTIFICATE" {
		return nil, errors.New("ca: invalid certificate PEM")
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return nil, err
	}
	kb, _ := pem.Decode(keyPEM)
	if kb == nil {
		return nil, errors.New("ca: invalid key PEM")
	}
	key, err := x509.ParseECPrivateKey(kb.Bytes)
	if err != nil {
		return nil, err
	}
	return &CA{Cert: cert, der: cert.Raw, key: key}, nil
}

// IssueServer issues a server certificate (ExtKeyUsageServerAuth) for the given
// DNS names and IPs, signed by the CA.
func (c *CA) IssueServer(commonName string, dnsNames []string, ips []net.IP) (certPEM, keyPEM []byte, err error) {
	return c.issue(commonName, dnsNames, ips, x509.ExtKeyUsageServerAuth)
}

// IssueClient issues a client certificate and key for a role, generated on the
// master. Used for operator, CI, and monitoring identities; workers instead
// send a CSR so their key never leaves the worker.
func (c *CA) IssueClient(commonName, role string) (certPEM, keyPEM []byte, err error) {
	return c.IssueClientFor(commonName, role, leafValidity)
}

// MaxClientValidity bounds how long a master-issued client identity lives.
const MaxClientValidity = leafValidity

// IssueClientFor is IssueClient with an explicit validity (at most
// MaxClientValidity), e.g. short-lived CI deployer identities. boxes, only
// for the deployer role, limits the identity to those Boxes (see BoxScope);
// none means every Box.
func (c *CA) IssueClientFor(commonName, role string, validity time.Duration, boxes ...string) (certPEM, keyPEM []byte, err error) {
	if !knownRole(role) {
		return nil, nil, fmt.Errorf("ca: unknown role %q", role)
	}
	if validity < time.Hour || validity > MaxClientValidity {
		return nil, nil, fmt.Errorf("ca: validity %s must be between 1h and %s", validity, MaxClientValidity)
	}
	if len(boxes) > 0 && role != RoleDeployer {
		return nil, nil, errors.New("ca: only deployer identities can be scoped to Boxes")
	}
	var uris []*url.URL
	for _, b := range boxes {
		if !validBoxName(b) {
			return nil, nil, fmt.Errorf("ca: %q is not a Box name", b)
		}
		uris = append(uris, &url.URL{Scheme: boxScheme, Host: "box", Path: "/" + b})
	}
	return c.issueFor(commonName, []string{role}, nil, nil, uris, x509.ExtKeyUsageClientAuth, validity)
}

const boxScheme = "kontiner"

// validBoxName matches the manifest's DNS-label rule for names.
func validBoxName(s string) bool {
	if len(s) == 0 || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

// Fingerprint identifies a certificate for pinning: "sha256:" and the hex
// SHA-256 of its DER encoding. A joining worker pins the cluster CA by it.
func Fingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// BoxScope returns the Boxes a deployer certificate is limited to, from its
// kontiner://box/NAME URIs; nil means unscoped. ok is false when a scope URI
// is malformed, which callers must treat as "no Box allowed".
func BoxScope(cert *x509.Certificate) (boxes []string, ok bool) {
	for _, u := range cert.URIs {
		if u.Scheme != boxScheme {
			continue
		}
		name := strings.TrimPrefix(u.Path, "/")
		if u.Host != "box" || !validBoxName(name) || u.RawQuery != "" || u.Fragment != "" {
			return nil, false
		}
		boxes = append(boxes, name)
	}
	return boxes, true
}

// VerifyCSR parses a PEM-encoded CSR, verifies its self-signature, and returns
// its subject common name. The master calls it before redeeming an enrollment
// token so a malformed or unsigned request never consumes a token.
func VerifyCSR(csrPEM []byte) (string, error) {
	b, _ := pem.Decode(csrPEM)
	if b == nil || b.Type != "CERTIFICATE REQUEST" {
		return "", errors.New("ca: invalid CSR PEM")
	}
	csr, err := x509.ParseCertificateRequest(b.Bytes)
	if err != nil {
		return "", err
	}
	if err := csr.CheckSignature(); err != nil {
		return "", fmt.Errorf("ca: csr signature: %w", err)
	}
	return csr.Subject.CommonName, nil
}

// Roles carried in a client certificate's Organization. A certificate has
// exactly one; the API authorizes by it.
const (
	RoleWorker     = "kontiner:workers"
	RoleOperator   = "kontiner:operators"
	RoleMonitoring = "kontiner:monitoring"
	// RoleDeployer is for CI: apply Boxes and follow or abort its own applies.
	RoleDeployer = "kontiner:deployers"
	RoleBox      = "kontiner:boxes"
	// RoleIngress is the ingress controller (kt setup traefik): it may only
	// read its routing configuration, TLS keys included.
	RoleIngress = "kontiner:ingress"
)

func knownRole(r string) bool {
	return r == RoleWorker || r == RoleOperator || r == RoleMonitoring || r == RoleDeployer || r == RoleBox || r == RoleIngress
}

// SignBoxCSR issues an instance identity with a master-selected Box name and
// instance ID. No subject attributes from the CSR are copied.
func (c *CA) SignBoxCSR(csrPEM []byte, box, instance, epoch string) ([]byte, error) {
	csr, err := parseCSR(csrPEM)
	if err != nil {
		return nil, err
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{SerialNumber: serial,
		Subject:   pkix.Name{CommonName: "box:" + box, Organization: []string{RoleBox}, OrganizationalUnit: []string{instance + "/" + epoch}},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.Cert, csr.PublicKey, c.key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

// RoleOf returns the role of a client certificate, or "" if it carries none or
// more than one.
func RoleOf(cert *x509.Certificate) string {
	if len(cert.Subject.Organization) != 1 || !knownRole(cert.Subject.Organization[0]) {
		return ""
	}
	return cert.Subject.Organization[0]
}

// SignClientCSR signs a worker's certificate signing request as a worker
// client certificate, so the worker's private key never leaves the worker. The
// CSR's self-signature is verified. Only the CSR's common name and key are
// used: the subject is rebuilt with the worker role, so a CSR cannot claim
// another role (such as operator) through its subject fields.
func (c *CA) SignClientCSR(csrPEM []byte) ([]byte, error) {
	csr, err := parseCSR(csrPEM)
	if err != nil {
		return nil, err
	}
	return c.signClient(csr, csr.Subject.CommonName, RoleWorker)
}

func parseCSR(csrPEM []byte) (*x509.CertificateRequest, error) {
	b, _ := pem.Decode(csrPEM)
	if b == nil || b.Type != "CERTIFICATE REQUEST" {
		return nil, errors.New("ca: invalid CSR PEM")
	}
	csr, err := x509.ParseCertificateRequest(b.Bytes)
	if err != nil {
		return nil, err
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, fmt.Errorf("ca: csr signature: %w", err)
	}
	return csr, nil
}

func (c *CA) signClient(csr *x509.CertificateRequest, cn, role string) ([]byte, error) {
	if cn == "" || !knownRole(role) {
		return nil, errors.New("ca: client certificate needs a common name and a known role")
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	now := time.Now().Add(-time.Minute)
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: cn, Organization: []string{role}},
		NotBefore:    now,
		NotAfter:     now.Add(leafValidity),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.Cert, csr.PublicKey, c.key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

func (c *CA) issue(commonName string, dnsNames []string, ips []net.IP, eku x509.ExtKeyUsage) (certPEM, keyPEM []byte, err error) {
	return c.issueWith(commonName, nil, dnsNames, ips, eku)
}

func (c *CA) issueWith(commonName string, org, dnsNames []string, ips []net.IP, eku x509.ExtKeyUsage) (certPEM, keyPEM []byte, err error) {
	return c.issueFor(commonName, org, dnsNames, ips, nil, eku, leafValidity)
}

// Backdate is how far before its issue a leaf certificate's NotBefore is
// set, to tolerate clock skew between hosts.
const Backdate = time.Minute

func (c *CA) issueFor(commonName string, org, dnsNames []string, ips []net.IP, uris []*url.URL, eku x509.ExtKeyUsage, validity time.Duration) (certPEM, keyPEM []byte, err error) {
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, nil, err
	}
	now := time.Now().Add(-Backdate)
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: commonName, Organization: org},
		NotBefore:    now,
		NotAfter:     now.Add(validity),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{eku},
		DNSNames:     dnsNames,
		IPAddresses:  ips,
		URIs:         uris,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.Cert, &leafKey.PublicKey, c.key)
	if err != nil {
		return nil, nil, err
	}
	kb, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		return nil, nil, err
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
	return certPEM, keyPEM, nil
}

// SaveTo writes the CA certificate and key into dir (ca.crt, ca.key).
func (c *CA) SaveTo(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, caCertFile), c.CertPEM(), 0o644); err != nil {
		return err
	}
	keyPEM, err := c.KeyPEM()
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, caKeyFile), keyPEM, 0o600)
}

// LoadFrom loads a CA previously saved with SaveTo. The boolean reports whether
// a CA exists in dir.
func LoadFrom(dir string) (*CA, bool, error) {
	certPEM, err := os.ReadFile(filepath.Join(dir, caCertFile))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	keyPEM, err := os.ReadFile(filepath.Join(dir, caKeyFile))
	if err != nil {
		return nil, false, err
	}
	c, err := Load(certPEM, keyPEM)
	if err != nil {
		return nil, false, err
	}
	return c, true, nil
}

func randomSerial() (*big.Int, error) {
	max := new(big.Int).Lsh(big.NewInt(1), 128)
	n, err := rand.Int(rand.Reader, max)
	if err != nil {
		return nil, fmt.Errorf("ca: serial: %w", err)
	}
	return n, nil
}
