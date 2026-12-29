package master

import (
	"cmp"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/store"
	"github.com/savana-id/kontiner/sdk"
)

// PortalBox is the Box kt setup portal installs. PortalIdentitySecret is its
// Secret with the operator identity PortalIdentity, as ca.crt, client.crt, and
// client.key.
const (
	PortalBox            = "portal"
	PortalIdentitySecret = "identity"
	PortalIdentity       = "portal"
)

// portalRenewBefore: a portal identity closer to expiry than this is replaced.
const portalRenewBefore = 60 * 24 * time.Hour

// EnsurePortalIdentity makes sure that the portal's Secret has a certificate
// that works for at least portalRenewBefore, and returns when it expires and
// whether it is new. The key never leaves the master, except to the portal. The
// caller rolls the Box out. The replaced certificate stays valid until it
// expires, so that the portal works until then.
func (m *Master) EnsurePortalIdentity(now time.Time) (notAfter time.Time, issued bool, err error) {
	values, err := m.SecretValues(PortalBox, PortalIdentitySecret)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return time.Time{}, false, err
	}
	if cert := parseCert(values["client.crt"]); cert != nil && len(values["client.key"]) > 0 {
		ok, err := m.portalCertWorks(cert, values["ca.crt"], now)
		if err != nil {
			return time.Time{}, false, err
		}
		if ok {
			return cert.NotAfter, false, nil
		}
	}
	cert, key, err := m.CA.IssueClientFor(PortalIdentity, ca.RoleOperator, ca.MaxClientValidity)
	if err != nil {
		return time.Time{}, false, err
	}
	// A certificate of the second in which the name was revoked is revoked too.
	if revoked, _, err := m.Revoked(parseCert(cert), now); err != nil || revoked {
		return time.Time{}, false, cmp.Or(err, errors.New("the identity portal was revoked just now: run this again in a few seconds"))
	}
	if _, err := m.PutSecret(PortalBox, PortalIdentitySecret, "", sdk.SecretUpdate{Values: map[string][]byte{
		"ca.crt": m.CA.CertPEM(), "client.crt": cert, "client.key": key}}); err != nil {
		return time.Time{}, false, err
	}
	return parseCert(cert).NotAfter, true, nil
}

func (m *Master) portalCertWorks(cert *x509.Certificate, root []byte, now time.Time) (bool, error) {
	if string(root) != string(m.CA.CertPEM()) || cert.CheckSignatureFrom(m.CA.Cert) != nil ||
		cert.Subject.CommonName != PortalIdentity || ca.RoleOf(cert) != ca.RoleOperator ||
		cert.NotAfter.Sub(now) <= portalRenewBefore {
		return false, nil
	}
	revoked, _, err := m.Revoked(cert, now)
	return !revoked, err
}

func parseCert(raw []byte) *x509.Certificate {
	b, _ := pem.Decode(raw)
	if b == nil {
		return nil
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return nil
	}
	return c
}
