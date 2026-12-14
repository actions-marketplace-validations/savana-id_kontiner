package ca

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"time"
)

// ErrRenewalDenied means the presented identity may not renew.
var ErrRenewalDenied = errors.New("ca: renewal denied")

func parseCertPEM(certPEM []byte) (*x509.Certificate, error) {
	b, _ := pem.Decode(certPEM)
	if b == nil || b.Type != "CERTIFICATE" {
		return nil, errors.New("ca: invalid certificate PEM")
	}
	return x509.ParseCertificate(b.Bytes)
}

// SignRenewal issues a fresh client certificate for a worker that
// authenticates with its current one. The presented certificate must chain to
// this CA, be a client certificate, and be valid at now (an expired worker
// must re-enroll with a token). The CSR must be self-signed, carry the same
// common name, and use a new key, so every renewal also rotates the key. It
// returns the common name the new certificate was issued to.
func (c *CA) SignRenewal(presentedCertPEM, csrPEM []byte, now time.Time) ([]byte, string, error) {
	cur, err := parseCertPEM(presentedCertPEM)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrRenewalDenied, err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(c.Cert)
	if _, err := cur.Verify(x509.VerifyOptions{
		Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err != nil {
		return nil, "", fmt.Errorf("%w: presented certificate: %v", ErrRenewalDenied, err)
	}

	role := RoleOf(cur)
	if role == "" {
		return nil, "", fmt.Errorf("%w: presented certificate has no Kontiner role", ErrRenewalDenied)
	}
	csr, err := parseCSR(csrPEM)
	if err != nil {
		return nil, "", err
	}
	if csr.Subject.CommonName != cur.Subject.CommonName {
		return nil, "", fmt.Errorf("%w: CSR is for %q, presented identity is %q",
			ErrRenewalDenied, csr.Subject.CommonName, cur.Subject.CommonName)
	}
	oldKey, err := x509.MarshalPKIXPublicKey(cur.PublicKey)
	if err != nil {
		return nil, "", err
	}
	newKey, err := x509.MarshalPKIXPublicKey(csr.PublicKey)
	if err != nil {
		return nil, "", err
	}
	if bytes.Equal(oldKey, newKey) {
		return nil, "", fmt.Errorf("%w: renewal must use a new key", ErrRenewalDenied)
	}
	// The role comes from the presented certificate, never from the CSR.
	certPEM, err := c.signClient(csr, cur.Subject.CommonName, role)
	if err != nil {
		return nil, "", err
	}
	return certPEM, cur.Subject.CommonName, nil
}

// RenewAfter is the share of a certificate's lifetime after which the worker
// renews: two thirds, leaving a third of the lifetime to retry through master
// outages.
const RenewAfter = 2.0 / 3.0

// NeedsRenewal reports whether certPEM has passed RenewAfter of its lifetime
// at now, and when it expires.
func NeedsRenewal(certPEM []byte, now time.Time) (bool, time.Time, error) {
	cert, err := parseCertPEM(certPEM)
	if err != nil {
		return false, time.Time{}, err
	}
	life := cert.NotAfter.Sub(cert.NotBefore)
	due := cert.NotBefore.Add(time.Duration(float64(life) * RenewAfter))
	return !now.Before(due), cert.NotAfter, nil
}
