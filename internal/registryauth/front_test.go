package registryauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeCert(t *testing.T, dir, cn string) (string, string) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	cert, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600)
	os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
	return cert, keyPath
}

func TestFrontServesAndReloadsCertificate(t *testing.T) {
	dir := t.TempDir()
	cert, key := writeCert(t, dir, "first")
	f := Front{Listen: "127.0.0.1:0", CertFile: cert, KeyFile: key, Box: "kontiner-registry", Workload: "registry", Port: 5000}
	if err := f.Validate(); err != nil {
		t.Fatal(err)
	}
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	up := startPlain(t, upstream)
	store := Store{Path: filepath.Join(dir, "users.json")}
	secret, _ := store.Add("w1", RolePull)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, ln, f, &Proxy{Store: store, Upstream: up}) }()

	get := func() (string, int) {
		t.Helper()
		var seen string
		c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true,
			VerifyConnection: func(cs tls.ConnectionState) error { seen = cs.PeerCertificates[0].Subject.CommonName; return nil }}}}
		req, _ := http.NewRequest(http.MethodGet, "https://"+ln.Addr().String()+"/v2/", nil)
		req.SetBasicAuth("w1", secret)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return seen, resp.StatusCode
	}
	if cn, code := get(); cn != "first" || code != http.StatusOK {
		t.Errorf("first: %s %d", cn, code)
	}
	time.Sleep(20 * time.Millisecond) // a distinct mtime
	writeCert(t, dir, "renewed")
	if cn, _ := get(); cn != "renewed" {
		t.Errorf("after renewal the front serves %q", cn)
	}
	os.WriteFile(cert, []byte("garbage"), 0o644)
	if cn, _ := get(); cn != "renewed" {
		t.Errorf("a broken renewal replaced the certificate: %q", cn)
	}
	// Plain HTTP is not served.
	if resp, err := http.Get("http://" + ln.Addr().String() + "/v2/"); err == nil {
		if resp.StatusCode < 400 {
			t.Errorf("plain HTTP answered %d", resp.StatusCode)
		}
		resp.Body.Close()
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("serve: %v", err)
	}
	if err := Serve(context.Background(), Front{Listen: "127.0.0.1:0", CertFile: filepath.Join(dir, "none.pem"), KeyFile: key, Box: "b", Workload: "w", Port: 1}, &Proxy{}); err == nil {
		t.Error("served without a certificate")
	}
}

func startPlain(t *testing.T, h http.Handler) *url.URL {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return &url.URL{Scheme: "http", Host: ln.Addr().String()}
}

func TestFrontValidate(t *testing.T) {
	ok := Front{Listen: ":5000", CertFile: "c", KeyFile: "k", Box: "b", Workload: "w", Port: 5000}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, mod := range []func(*Front){
		func(f *Front) { f.Listen = "5000" }, func(f *Front) { f.CertFile = "" }, func(f *Front) { f.Port = 70000 }, func(f *Front) { f.Box = "" },
	} {
		f := ok
		mod(&f)
		if f.Validate() == nil {
			t.Errorf("accepted %+v", f)
		}
	}
}
