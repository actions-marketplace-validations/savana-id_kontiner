package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/worker"
	"github.com/savana-id/kontiner/sdk"
)

type secretSink struct {
	current *sdk.SecretMetadata
	values  map[string][]byte
	writes  int
}

func (s *secretSink) SecretBindings(context.Context, string) ([]sdk.SecretBinding, error) {
	path := "db"
	return []sdk.SecretBinding{{Name: "notes-config", VaultPath: &path, Current: s.current}, {Name: "manually-managed"}}, nil
}

func (s *secretSink) PutSecret(_ context.Context, box, name string, u sdk.SecretUpdate) (sdk.SecretMetadata, error) {
	if box != "notes" || name != "notes-config" {
		return sdk.SecretMetadata{}, fmt.Errorf("unexpected Secret destination")
	}
	m := sdk.SecretMetadata{Name: name, Source: u.Source, SourceVersion: u.SourceVersion}
	s.current, s.values = &m, u.Values
	s.writes++
	return m, nil
}

func TestRejectsForeignVaultPath(t *testing.T) {
	for _, path := range []string{"kontiner/other/db", "kontiner/notes/../other/db", "kontiner/notes/%2e%2e/other"} {
		c := config{Box: "notes", Address: "https://vault.example", Mount: "kv", Role: "plugin-notes",
			Bindings: map[string]binding{"notes-config": {Path: path, Keys: map[string]string{"db": "password"}}}}
		if err := c.validate(); err == nil {
			t.Errorf("accepted %q", path)
		}
	}
}

// This test uses a fresh TLS Vault dev server and ephemeral credentials.
func TestVaultCertAuthAndRotation(t *testing.T) {
	if os.Getenv("KONTINER_VAULT_TEST") != "1" {
		t.Skip("set KONTINER_VAULT_TEST=1 to test with the local vault binary")
	}
	vaultBin, err := exec.LookPath("vault")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listen := listener.Addr().String()
	listener.Close()
	dir := t.TempDir()
	const adminToken = "kontiner-local-integration-test"
	cmd := exec.CommandContext(ctx, vaultBin, "server", "-dev", "-dev-tls", "-dev-no-store-token", "-dev-tls-cert-dir="+dir,
		"-dev-listen-address="+listen, "-dev-root-token-id="+adminToken)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop := func() {
		if !stopped {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			stopped = true
		}
	}
	t.Cleanup(stop)

	var roots *x509.CertPool
	var admin *http.Client
	addr := "https://" + listen
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		pem, err := os.ReadFile(filepath.Join(dir, "vault-ca.pem"))
		if err == nil {
			roots = x509.NewCertPool()
			if !roots.AppendCertsFromPEM(pem) {
				t.Fatal("invalid Vault dev CA")
			}
			admin = &http.Client{Timeout: time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}}}
			res, err := admin.Get(addr + "/v1/sys/health")
			if err == nil {
				res.Body.Close()
				if res.StatusCode == 200 {
					break
				}
			}
			admin = nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	if admin == nil {
		t.Fatal("Vault dev TLS server did not become ready")
	}
	post := func(path string, payload any) {
		t.Helper()
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, addr+path, bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Vault-Token", adminToken)
		req.Header.Set("Content-Type", "application/json")
		res, err := admin.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode/100 != 2 {
			body, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
			t.Fatalf("%s: HTTP %d %s", path, res.StatusCode, body)
		}
	}
	authority, err := ca.Generate("test Kontiner CA")
	if err != nil {
		t.Fatal(err)
	}
	post("/v1/sys/mounts/kv", map[string]any{"type": "kv", "options": map[string]string{"version": "2"}})
	post("/v1/sys/auth/cert", map[string]string{"type": "cert"})
	post("/v1/sys/policies/acl/notes", map[string]string{"policy": `path "kv/data/kontiner/notes/*" { capabilities = ["read"] }`})
	post("/v1/auth/cert/certs/plugin-notes", map[string]any{"certificate": string(authority.CertPEM()), "allowed_common_names": []string{"box:plugin-notes"},
		"token_policies": []string{"notes"}, "token_ttl": "1m", "token_max_ttl": "2m", "token_no_default_policy": true})
	save := func(path, value string) {
		post("/v1/kv/data/"+path, map[string]any{"data": map[string]string{"password": value}})
	}
	post("/v1/kv/data/kontiner/notes/db", map[string]any{"data": map[string]string{"password": "initial", "EXTRA": "one"}})
	save("kontiner/other/db", "foreign")

	c := config{Box: "notes", Address: addr, Mount: "kv", Role: "plugin-notes"}
	if err = c.validate(); err != nil {
		t.Fatal(err)
	}
	tlsFor := func(box string, pool *x509.CertPool) *tls.Config {
		t.Helper()
		key, csr, err := worker.GenerateCSR("ignored")
		if err != nil {
			t.Fatal(err)
		}
		pem, err := authority.SignBoxCSR(csr, box, "instance", "0")
		if err != nil {
			t.Fatal(err)
		}
		pair, err := tls.X509KeyPair(pem, key)
		if err != nil {
			t.Fatal(err)
		}
		return &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool, Certificates: []tls.Certificate{pair}}
	}
	client := newVault(c, tlsFor("plugin-notes", roots))
	sink := &secretSink{}
	if err = reconcile(ctx, c, sink, client); err != nil || string(sink.values["password"]) != "initial" || sink.writes != 1 || string(sink.values["EXTRA"]) != "one" {
		t.Fatalf("initial sync: %v", err)
	}
	if err = reconcile(ctx, c, sink, client); err != nil || sink.writes != 1 {
		t.Fatalf("unchanged version wrote a second time: %v", err)
	}
	save("kontiner/notes/db", "rotated")
	if err = reconcile(ctx, c, sink, client); err != nil || string(sink.values["password"]) != "rotated" || sink.writes != 2 || len(sink.values) != 1 {
		t.Fatalf("rotation: %v", err)
	}
	if _, _, err = client.read(ctx, "kontiner/other/db"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("Vault allowed the foreign path: %v", err)
	}
	if _, _, err = newVault(c, tlsFor("other-plugin", roots)).read(ctx, "kontiner/notes/db"); err == nil {
		t.Fatal("Vault cert role accepted a different Box identity")
	}
	if _, _, err = newVault(c, tlsFor("plugin-notes", x509.NewCertPool())).read(ctx, "kontiner/notes/db"); err == nil {
		t.Fatal("untrusted Vault server accepted")
	}
	stop()
	if err = reconcile(ctx, c, sink, client); err == nil || string(sink.values["password"]) != "rotated" || sink.writes != 2 {
		t.Fatalf("Vault outage changed the last value: %v", err)
	}
}
