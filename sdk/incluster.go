package sdk

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"os"
	"path/filepath"
)

// InClusterTLS loads the Kontiner trust bundle and presents the current Box
// certificate for each new handshake. The identity files are mounted by the
// worker and can be replaced while this client is running.
func InClusterTLS(dir string) (*tls.Config, error) {
	pem, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("invalid Kontiner CA bundle")
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
			return &pair, err
		}}, nil
}

// InCluster connects using the worker-provided identity.
func InCluster() (*Client, error) {
	cfg, err := InClusterTLS("/run/kontiner")
	if err != nil {
		return nil, err
	}
	return New(Config{Server: os.Getenv("KONTINER_API_URL"), TLSConfig: cfg})
}
