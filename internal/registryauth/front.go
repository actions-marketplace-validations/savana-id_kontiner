package registryauth

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

// Front configures the registry's public HTTPS endpoint on a worker
// (written by `kontiner registry init`).
type Front struct {
	// Listen is the host address, e.g. ":5000".
	Listen   string `json:"listen"`
	CertFile string `json:"certFile"`
	KeyFile  string `json:"keyFile"`
	// Box and Workload name the bootstrap workload running the registry;
	// Port is the registry's port inside the container.
	Box      string `json:"box"`
	Workload string `json:"workload"`
	Port     int    `json:"port"`
}

// LoadFront reads the front config; ok is false when there is none.
func LoadFront(path string) (f Front, ok bool, err error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Front{}, false, nil
	}
	if err != nil {
		return Front{}, false, err
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return Front{}, false, fmt.Errorf("%s: %w", path, err)
	}
	if err := f.Validate(); err != nil {
		return Front{}, false, fmt.Errorf("%s: %w", path, err)
	}
	return f, true, nil
}

// Validate checks that every field is set.
func (f Front) Validate() error {
	if f.Listen == "" || f.CertFile == "" || f.KeyFile == "" || f.Box == "" || f.Workload == "" || f.Port <= 0 || f.Port > 65535 {
		return errors.New("listen, certFile, keyFile, box, workload and port are required")
	}
	if _, _, err := net.SplitHostPort(f.Listen); err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	return nil
}

// Serve runs the HTTPS front until ctx ends. The certificate is reloaded
// on each handshake when its files change, so renewals need no restart.
func Serve(ctx context.Context, f Front, p *Proxy) error {
	if _, err := tls.LoadX509KeyPair(f.CertFile, f.KeyFile); err != nil {
		return fmt.Errorf("registry certificate: %w", err)
	}
	ln, err := net.Listen("tcp", f.Listen)
	if err != nil {
		return err
	}
	return serve(ctx, ln, f, p)
}

func serve(ctx context.Context, ln net.Listener, f Front, p *Proxy) error {
	certs := &certReloader{cert: f.CertFile, key: f.KeyFile}
	srv := &http.Server{
		Handler:           p,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: certs.get},
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	p.logf("serving https on %s", ln.Addr())
	if err := srv.ServeTLS(ln, "", ""); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

type certReloader struct {
	cert, key string
	mu        sync.Mutex
	loaded    *tls.Certificate
	mtime     time.Time
}

func (c *certReloader) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fi, err := os.Stat(c.cert)
	if err != nil {
		if c.loaded != nil {
			return c.loaded, nil
		}
		return nil, err
	}
	if c.loaded != nil && fi.ModTime().Equal(c.mtime) {
		return c.loaded, nil
	}
	pair, err := tls.LoadX509KeyPair(c.cert, c.key)
	if err != nil {
		if c.loaded != nil {
			return c.loaded, nil // keep serving the last good pair
		}
		return nil, fmt.Errorf("registry certificate: %w", err)
	}
	c.loaded, c.mtime = &pair, fi.ModTime()
	return c.loaded, nil
}
