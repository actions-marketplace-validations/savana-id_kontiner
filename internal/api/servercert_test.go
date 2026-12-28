package api

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/master"
)

// renewEnv is a listener with a simulated clock.
type renewEnv struct {
	t     *testing.T
	m     *master.Master
	addr  string
	clock atomic.Int64 // Unix seconds
	calls atomic.Int32
	fail  atomic.Bool
}

func (e *renewEnv) now() time.Time { return time.Unix(e.clock.Load(), 0) }

func newRenewEnv(t *testing.T, public bool) *renewEnv {
	t.Helper()
	m, err := master.Bootstrap(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	e := &renewEnv{t: t, m: m}
	e.clock.Store(time.Now().Unix())
	source := func(now time.Time) ([]byte, []byte, error) {
		e.calls.Add(1)
		if e.fail.Load() {
			return nil, nil, errors.New("disk full")
		}
		if public {
			c, k, _, err := m.PublicServerCert(net.ParseIP("127.0.0.1"), now)
			return c, k, err
		}
		c, k, _, err := m.APIServerCert([]string{"localhost", "127.0.0.1"}, now)
		return c, k, err
	}
	config := RenewingTLSConfig
	if public {
		config = PublicRenewingTLSConfig
	}
	cfg, err := config(m.CA, source, e.now)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.Listener = tls.NewListener(srv.Listener, cfg)
	srv.Start()
	t.Cleanup(srv.Close)
	e.addr = srv.Listener.Addr().String()
	return e
}

// dial makes a new connection as a client whose clock shows the simulated
// time, and returns the server's certificate. An empty serverName dials the
// IP address. Only the server's side of the handshake is checked: with TLS 1.3
// it ends before the server looks at a client certificate.
func (e *renewEnv) dial(serverName string) (*x509.Certificate, error) {
	pool := x509.NewCertPool()
	pool.AddCert(e.m.CA.Cert)
	conn, err := tls.Dial("tcp", e.addr, &tls.Config{RootCAs: pool, ServerName: serverName, Time: e.now, MinVersion: tls.VersionTLS13})
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return conn.ConnectionState().PeerCertificates[0], nil
}

// A master that runs for three years without a restart stays reachable.
func TestServerCertificateRenewsWithoutRestart(t *testing.T) {
	for _, public := range []bool{false, true} {
		e := newRenewEnv(t, public)
		serials := map[string]bool{}
		for day := 0; day <= 3*365; day += 15 {
			names := []string{""} // an IP address, as most workers dial
			if !public {
				names = append(names, "localhost")
			}
			for _, name := range names {
				cert, err := e.dial(name)
				if err != nil {
					t.Fatalf("public %v, day %d, server name %q: %v", public, day, name, err)
				}
				if left := cert.NotAfter.Sub(e.now()); left < 100*24*time.Hour {
					t.Errorf("public %v, day %d: served a certificate with only %s left", public, day, left)
				}
				serials[cert.SerialNumber.String()] = true
			}
			e.clock.Add(15 * 24 * 3600)
		}
		// 365-day certificates, renewed after about 243 days: 4 to 5 in 3 years.
		if len(serials) < 4 || len(serials) > 5 {
			t.Errorf("public %v: %d certificates in three years, want 4 or 5", public, len(serials))
		}
	}
}

// Without renewal the same clock makes the certificate expire, so the test
// above does check something.
func TestStaticServerCertificateExpires(t *testing.T) {
	e := newRenewEnv(t, false)
	e.fail.Store(true)
	e.clock.Add(366 * 24 * 3600)
	var invalid x509.CertificateInvalidError
	if _, err := e.dial(""); !errors.As(err, &invalid) || invalid.Reason != x509.Expired {
		t.Errorf("dial after a year without renewal: %v, want an expired certificate", err)
	}
}

func TestFailedRenewalKeepsTheCertificateAndRetries(t *testing.T) {
	e := newRenewEnv(t, false)
	before, err := e.dial("")
	if err != nil {
		t.Fatal(err)
	}
	e.clock.Add(250 * 24 * 3600) // due, not expired
	e.fail.Store(true)
	during, err := e.dial("")
	if err != nil || during.SerialNumber.Cmp(before.SerialNumber) != 0 {
		t.Fatalf("during the failure: %v", err)
	}
	e.fail.Store(false)
	e.clock.Add(3600)
	after, err := e.dial("")
	if err != nil || after.SerialNumber.Cmp(before.SerialNumber) == 0 {
		t.Errorf("not renewed after the failure ended: %v", err)
	}
}

func TestServerCertificateCheckedAtMostHourly(t *testing.T) {
	e := newRenewEnv(t, false)
	e.clock.Add(3600)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, err := e.dial(""); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := e.calls.Load(); n != 2 { // at the start, and once now
		t.Errorf("certificate read %d times, want 2", n)
	}
	e.clock.Add(-10 * 24 * 3600) // the host's clock was corrected backwards
	if _, err := e.dial(""); err == nil {
		t.Error("a certificate from the future was accepted")
	}
	if n := e.calls.Load(); n != 3 {
		t.Errorf("a clock set back is not checked again: %d reads", n)
	}
}
