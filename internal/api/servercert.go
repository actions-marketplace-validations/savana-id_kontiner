package api

import (
	"crypto/tls"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
)

// certCheckEvery is how often a running listener asks for its certificate
// again. The certificate is due after two thirds of its lifetime, which
// leaves months of retries before it expires.
const certCheckEvery = time.Hour

// CertSource returns the server certificate and key to use at now, issuing
// new ones when they are due.
type CertSource func(now time.Time) (certPEM, keyPEM []byte, err error)

// RenewingTLSConfig is TLSConfig for a listener that keeps its certificate
// current while it runs. now is nil outside tests.
func RenewingTLSConfig(authority *ca.CA, source CertSource, now func() time.Time) (*tls.Config, error) {
	if now == nil {
		now = time.Now
	}
	at := now()
	certPEM, keyPEM, err := source(at)
	if err != nil {
		return nil, err
	}
	cfg, err := TLSConfig(authority, certPEM, keyPEM)
	if err != nil {
		return nil, err
	}
	c := &renewingCert{authority: authority, source: source, now: now, checked: at.Round(0)}
	c.current.Store(&cfg.Certificates[0])
	// GetCertificate is not called for a client that names no server (one
	// that dials an IP address) while Certificates is set.
	cfg.Certificates, cfg.GetCertificate = nil, c.get
	return cfg, nil
}

// PublicRenewingTLSConfig is RenewingTLSConfig for the public listener (see
// PublicTLSConfig).
func PublicRenewingTLSConfig(authority *ca.CA, source CertSource, now func() time.Time) (*tls.Config, error) {
	cfg, err := RenewingTLSConfig(authority, source, now)
	if err != nil {
		return nil, err
	}
	return requireClientCert(cfg), nil
}

type renewingCert struct {
	authority *ca.CA
	source    CertSource
	now       func() time.Time
	current   atomic.Pointer[tls.Certificate]

	mu      sync.Mutex // held while checking
	checked time.Time  // wall clock, which also runs while the host sleeps
}

// get returns the certificate for a handshake. One handshake an hour checks
// it; the others are not held up. A failed renewal keeps the current one.
func (c *renewingCert) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	if !c.mu.TryLock() {
		return c.current.Load(), nil
	}
	defer c.mu.Unlock()
	now := c.now().Round(0)
	if since := now.Sub(c.checked); since >= 0 && since < certCheckEvery {
		return c.current.Load(), nil
	}
	c.checked = now
	certPEM, keyPEM, err := c.source(now)
	if err == nil {
		var pair *tls.Certificate
		if pair, err = serverPair(c.authority, certPEM, keyPEM); err == nil {
			c.current.Store(pair)
		}
	}
	if err != nil {
		log.Printf("api: server certificate not renewed: %v", err)
	}
	return c.current.Load(), nil
}
