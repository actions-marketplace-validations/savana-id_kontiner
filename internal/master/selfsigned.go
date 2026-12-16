package master

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"log"
	"math/big"
	"slices"
	"time"

	"github.com/savana-id/kontiner/internal/store"
	"github.com/savana-id/kontiner/sdk"
)

// SelfSignedWriter marks a tlsRef Secret the master generated because none
// existed. Any later write, by an operator or a plugin, replaces it.
const SelfSignedWriter = "kontiner:self-signed"

const (
	selfSignedSource      = "self-signed"
	selfSignedValidity    = 365 * 24 * time.Hour
	selfSignedRenewBefore = 30 * 24 * time.Hour
)

// ensureIngressCert creates the tlsRef Secret name of box with a
// self-signed certificate for hosts when it does not exist, and renews one
// it generated earlier that lacks a host or expires within 30 days. A
// Secret written by anyone else is left alone.
func (m *Master) ensureIngressCert(box, name string, hosts []string) error {
	key := secretPrefix(box) + name
	var rev int64
	it, err := m.KV.Get(key)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return err
	default:
		var cur storedSecret
		if err := json.Unmarshal(it.Value, &cur); err != nil {
			return err
		}
		if cur.Writer != SelfSignedWriter {
			return nil
		}
		if v, err := m.SecretValues(box, name); err == nil && certCovers(v[TLSCertKey], hosts, time.Now().Add(selfSignedRenewBefore)) {
			return nil
		}
		rev = it.Revision
	}
	certPEM, keyPEM, err := selfSignedCert(hosts)
	if err != nil {
		return err
	}
	update := sdk.SecretUpdate{Values: map[string][]byte{TLSCertKey: certPEM, TLSKeyKey: keyPEM},
		Source: selfSignedSource, SourceVersion: uint64(time.Now().Unix())}
	data, err := json.Marshal(update.Values)
	if err != nil {
		return err
	}
	enc, err := m.secretCipher(true)
	if err != nil {
		return err
	}
	if _, err = m.writeSecret(enc, key, name, SelfSignedWriter, update, data, rev); errors.Is(err, store.ErrConflict) {
		return nil // written concurrently; checked again on the next poll
	} else if err != nil {
		return err
	}
	log.Printf("ingress: %s/%s: generated a self-signed certificate for %v; replace the Secret with a trusted one", box, name, hosts)
	return nil
}

// certCovers reports whether the PEM certificate names every host and is
// still valid at until.
func certCovers(certPEM []byte, hosts []string, until time.Time) bool {
	b, _ := pem.Decode(certPEM)
	if b == nil {
		return false
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil || until.After(c.NotAfter) {
		return false
	}
	for _, h := range hosts {
		if !slices.Contains(c.DNSNames, h) {
			return false
		}
	}
	return true
}

// selfSignedCert returns a PEM certificate and PKCS#8 key for hosts.
func selfSignedCert(hosts []string) ([]byte, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, nil, err
	}
	now := time.Now().Add(-time.Minute)
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: hosts[0], Organization: []string{"Kontiner self-signed"}},
		DNSNames:              hosts,
		NotBefore:             now,
		NotAfter:              now.Add(selfSignedValidity),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}), nil
}
