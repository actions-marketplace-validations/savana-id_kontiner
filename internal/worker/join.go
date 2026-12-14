package worker

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// GenerateCSR creates a fresh ECDSA P-256 private key and a certificate signing
// request with the node name as its common name. The key is returned to the
// caller and never leaves the worker; only the CSR is sent to the master.
func GenerateCSR(nodeName string) (keyPEM, csrPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	return csrFor(nodeName, key)
}

// CSRForKey makes a CSR for an existing PEM key, e.g. to retry a join with
// the key saved before the first attempt.
func CSRForKey(nodeName string, keyPEM []byte) (csrPEM []byte, err error) {
	b, _ := pem.Decode(keyPEM)
	if b == nil || b.Type != "EC PRIVATE KEY" {
		return nil, errors.New("worker: pending key is not an EC PRIVATE KEY")
	}
	key, err := x509.ParseECPrivateKey(b.Bytes)
	if err != nil {
		return nil, err
	}
	_, csrPEM, err = csrFor(nodeName, key)
	return csrPEM, err
}

func csrFor(nodeName string, key *ecdsa.PrivateKey) (keyPEM, csrPEM []byte, err error) {
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: nodeName},
	}, key)
	if err != nil {
		return nil, nil, err
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
	csrPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})
	return keyPEM, csrPEM, nil
}

// Identity layout under dataDir/pki:
//
//	gen-<n>/worker.key, worker.crt, ca.crt   one complete identity per generation
//	current -> gen-<n>                       symlink, switched with an atomic rename
//
// A rotation writes and fsyncs a whole new generation, then renames a new
// symlink over `current`. A crash at any point leaves `current` naming either
// the old or the new complete pair, never a new key with an old certificate.
// The previous generation is kept for rollback; older ones are removed.

// IdentityDir returns the directory holding the active identity files.
func IdentityDir(dataDir string) string { return filepath.Join(dataDir, "pki", "current") }

// SaveIdentity persists a new identity generation and makes it current.
func SaveIdentity(dataDir string, keyPEM, clientCertPEM, caCertPEM []byte) error {
	if _, err := tls.X509KeyPair(clientCertPEM, keyPEM); err != nil {
		return fmt.Errorf("worker identity: key and certificate do not match: %w", err)
	}
	pki := filepath.Join(dataDir, "pki")
	if err := os.MkdirAll(pki, 0o700); err != nil {
		return err
	}
	gens, err := generations(pki)
	if err != nil {
		return err
	}
	next := 1
	if len(gens) > 0 {
		next = gens[len(gens)-1] + 1
	}
	genName := fmt.Sprintf("gen-%d", next)
	genDir := filepath.Join(pki, genName)
	if err := os.Mkdir(genDir, 0o700); err != nil {
		return err
	}
	for _, f := range []struct {
		name string
		data []byte
		mode os.FileMode
	}{
		{"worker.key", keyPEM, 0o600},
		{"worker.crt", clientCertPEM, 0o644},
		{"ca.crt", caCertPEM, 0o644},
	} {
		if err := writeSynced(filepath.Join(genDir, f.name), f.data, f.mode); err != nil {
			return err
		}
	}
	if err := syncDir(genDir); err != nil {
		return err
	}
	prev, _ := os.Readlink(filepath.Join(pki, "current"))
	tmpLink := filepath.Join(pki, ".current.tmp")
	_ = os.Remove(tmpLink)
	if err := os.Symlink(genName, tmpLink); err != nil {
		return err
	}
	if err := os.Rename(tmpLink, filepath.Join(pki, "current")); err != nil {
		return err
	}
	if err := syncDir(pki); err != nil {
		return err
	}
	// Keep the new generation and the one that was current before it (for
	// rollback). Anything else, including leftovers of an interrupted save, goes.
	for _, g := range gens {
		if name := fmt.Sprintf("gen-%d", g); name != prev {
			_ = os.RemoveAll(filepath.Join(pki, name))
		}
	}
	return nil
}

// LoadIdentity reads the current identity and checks the key matches the
// certificate.
func LoadIdentity(dataDir string) (keyPEM, certPEM, caPEM []byte, err error) {
	dir := IdentityDir(dataDir)
	if keyPEM, err = os.ReadFile(filepath.Join(dir, "worker.key")); err != nil {
		return nil, nil, nil, err
	}
	if certPEM, err = os.ReadFile(filepath.Join(dir, "worker.crt")); err != nil {
		return nil, nil, nil, err
	}
	if caPEM, err = os.ReadFile(filepath.Join(dir, "ca.crt")); err != nil {
		return nil, nil, nil, err
	}
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		return nil, nil, nil, fmt.Errorf("worker identity: key and certificate do not match: %w", err)
	}
	return keyPEM, certPEM, caPEM, nil
}

func generations(pki string) ([]int, error) {
	entries, err := os.ReadDir(pki)
	if err != nil {
		return nil, err
	}
	var out []int
	for _, e := range entries {
		if n, ok := strings.CutPrefix(e.Name(), "gen-"); ok && e.IsDir() {
			if v, err := strconv.Atoi(n); err == nil && v > 0 {
				out = append(out, v)
			}
		}
	}
	sort.Ints(out)
	return out, nil
}

func writeSynced(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
