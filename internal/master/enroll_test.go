package master

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"github.com/savana-id/kontiner/internal/enroll"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/version"
	"github.com/savana-id/kontiner/internal/worker"
)

// TestEnrollEndToEnd walks the full join handshake in-process: the worker makes
// a key+CSR, the master redeems the token, signs the cert, and registers the
// node; the signed cert verifies against the CA and the node is listable.
func TestEnrollEndToEnd(t *testing.T) {
	m, err := Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	token, err := m.IssueEnrollmentToken(time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	keyPEM, csrPEM, err := worker.GenerateCSR("worker-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(keyPEM) == 0 {
		t.Fatal("expected a worker key")
	}

	node := cluster.Node{AgentVersion: version.Version, Arch: "amd64", Allocatable: cluster.Resources{CPUMillis: 4000, MemBytes: 8 << 30}}
	res, err := m.Enroll(token, "worker-a", csrPEM, node)
	if err != nil {
		t.Fatalf("Enroll: %v", err)
	}

	// Signed client cert verifies against the CA for client auth.
	block, _ := pem.Decode(res.ClientCertPEM)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(m.CA.Cert)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Errorf("client cert should verify: %v", err)
	}
	if cert.Subject.CommonName != "worker-a" {
		t.Errorf("cert CN = %q, want worker-a", cert.Subject.CommonName)
	}

	// Node is registered and listable.
	nodes, err := m.Nodes.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].Name != "worker-a" || nodes[0].Arch != "amd64" {
		t.Errorf("registered nodes = %+v", nodes)
	}

	// The one-time token cannot be reused.
	_, csr2, _ := worker.GenerateCSR("worker-c")
	if _, err := m.Enroll(token, "worker-c", csr2, cluster.Node{AgentVersion: version.Version}); err == nil {
		t.Error("reusing a redeemed token should fail")
	}
}

func TestEnrollCNMismatch(t *testing.T) {
	m, err := Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	token, _ := m.IssueEnrollmentToken(time.Hour)
	_, csrPEM, _ := worker.GenerateCSR("worker-a")

	// CSR is for worker-a but we claim worker-b: identity mismatch.
	if _, err := m.Enroll(token, "worker-b", csrPEM, cluster.Node{AgentVersion: version.Version}); err == nil {
		t.Error("CN/nodeName mismatch should fail")
	}
	// Token must not have been redeemed by the failed attempt.
	_, csrB, _ := worker.GenerateCSR("worker-b")
	if _, err := m.Enroll(token, "worker-b", csrB, cluster.Node{AgentVersion: version.Version}); err != nil {
		t.Errorf("token should still be valid after a pre-redeem failure: %v", err)
	}
}

func TestEnrollDuplicateNodeRejectedBeforeRedeem(t *testing.T) {
	m, err := Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	t1, _ := m.IssueEnrollmentToken(time.Hour)
	_, csr1, _ := worker.GenerateCSR("worker-a")
	if _, err := m.Enroll(t1, "worker-a", csr1, cluster.Node{AgentVersion: version.Version}); err != nil {
		t.Fatal(err)
	}

	// A second enrollment for the same node name is refused, and the second
	// token is not consumed (duplicate checked before redeem).
	t2, _ := m.IssueEnrollmentToken(time.Hour)
	_, csr1b, _ := worker.GenerateCSR("worker-a")
	if _, err := m.Enroll(t2, "worker-a", csr1b, cluster.Node{AgentVersion: version.Version}); err == nil {
		t.Error("duplicate node registration should fail")
	}
	// t2 still valid for a different node.
	_, csrNew, _ := worker.GenerateCSR("worker-d")
	if _, err := m.Enroll(t2, "worker-d", csrNew, cluster.Node{AgentVersion: version.Version}); err != nil {
		t.Errorf("token should remain valid after duplicate-node rejection: %v", err)
	}
}

func TestRenewRotatesAndRespectsFencing(t *testing.T) {
	m, err := Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	token, _ := m.IssueEnrollmentToken(time.Hour)
	_, csr, _ := worker.GenerateCSR("worker-a")
	res, err := m.Enroll(token, "worker-a", csr, cluster.Node{AgentVersion: version.Version, Arch: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	_, csr2, _ := worker.GenerateCSR("worker-a")
	renewed, err := m.Renew(res.ClientCertPEM, csr2, time.Now())
	if err != nil {
		t.Fatalf("renew: %v", err)
	}
	if string(renewed.ClientCertPEM) == string(res.ClientCertPEM) || renewed.Node.Name != "worker-a" {
		t.Error("renewal did not issue a new certificate")
	}

	if _, err := m.Nodes.Fence("worker-a", nil, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	_, csr3, _ := worker.GenerateCSR("worker-a")
	if _, err := m.Renew(renewed.ClientCertPEM, csr3, time.Now()); !errors.Is(err, ca.ErrRenewalDenied) {
		t.Errorf("fenced node renewed: err = %v", err)
	}

	// A certificate for a node that was never registered is denied.
	cert, _, _ := m.CA.IssueClient("ghost", ca.RoleWorker)
	_, csr4, _ := worker.GenerateCSR("ghost")
	if _, err := m.Renew(cert, csr4, time.Now()); !errors.Is(err, ca.ErrRenewalDenied) {
		t.Errorf("unregistered node renewed: err = %v", err)
	}
}

func TestEnrollAndReconnectEnforceVersionSkew(t *testing.T) {
	m, err := Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	m.Version = "1.4.0"
	for _, v := range []string{"", "2.4.0", "1.5.0", "1.2.9"} {
		token, _ := m.IssueEnrollmentToken(time.Hour)
		_, csr, _ := worker.GenerateCSR("worker-x")
		if _, err := m.Enroll(token, "worker-x", csr, cluster.Node{AgentVersion: v}); !errors.Is(err, version.ErrIncompatible) {
			t.Errorf("worker %q enrolled against master 1.4.0: err = %v", v, err)
		}
	}
	token, _ := m.IssueEnrollmentToken(time.Hour)
	_, csr, _ := worker.GenerateCSR("worker-a")
	if _, err := m.Enroll(token, "worker-a", csr, cluster.Node{AgentVersion: "1.3.7"}); err != nil {
		t.Fatalf("one minor behind rejected: %v", err)
	}
	// After upgrading the agent past the master, the reconnect is refused
	// and the node is cordoned so it takes no new work.
	if err := m.ReportAgentVersion("worker-a", "1.5.0"); !errors.Is(err, version.ErrIncompatible) {
		t.Fatalf("err = %v", err)
	}
	n, _ := m.Nodes.Get("worker-a")
	if !n.Cordoned || n.AgentVersion != "1.5.0" {
		t.Errorf("node = cordoned %v version %q", n.Cordoned, n.AgentVersion)
	}
	if err := m.ReportAgentVersion("worker-a", "1.4.2"); err != nil {
		t.Errorf("compatible version rejected: %v", err)
	}
}

// A join whose response was lost can be retried with the same token, node,
// and key until the node first reports; nothing else can reuse it.
func TestEnrollResumeAfterLostResponse(t *testing.T) {
	m, err := Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	node := cluster.Node{AgentVersion: version.Version}
	tok, _ := m.IssueEnrollmentToken(time.Hour)
	key, csr, _ := worker.GenerateCSR("worker-a")
	if _, err := m.Enroll(tok, "worker-a", csr, node); err != nil {
		t.Fatal(err)
	}
	// Retry with the same key (a new CSR for it): signed again.
	csr2, _ := worker.CSRForKey("worker-a", key)
	res, err := m.Enroll(tok, "worker-a", csr2, node)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if _, err := tls.X509KeyPair(res.ClientCertPEM, key); err != nil {
		t.Errorf("resumed certificate does not match the key: %v", err)
	}
	// Another key, another node name, or another token cannot resume.
	_, otherCSR, _ := worker.GenerateCSR("worker-a")
	if _, err := m.Enroll(tok, "worker-a", otherCSR, node); err == nil {
		t.Error("resumed with another key")
	}
	tok2, _ := m.IssueEnrollmentToken(time.Hour)
	if _, err := m.Enroll(tok2, "worker-a", csr2, node); err == nil {
		t.Error("resumed with another token")
	}
	bKey, bCSR, _ := worker.GenerateCSR("worker-b")
	_ = bKey
	if _, err := m.Enroll(tok, "worker-b", bCSR, node); err == nil {
		t.Error("spent token redeemed for another node")
	}
	// Once the worker reports, the join is complete: no more resumption.
	if _, err := m.ReportStatus("worker-a", cluster.Report{AgentVersion: version.Version, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Enroll(tok, "worker-a", csr2, node); err == nil {
		t.Error("resumed after the node reported")
	}
}

// A join interrupted after the token was redeemed but before the node was
// registered completes on retry with the same key.
func TestEnrollResumeAfterRedeemOnly(t *testing.T) {
	m, err := Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	tok, _ := m.IssueEnrollmentToken(time.Hour)
	_, csr, _ := worker.GenerateCSR("worker-a")
	digest, err := csrKeyDigest(csr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Tokens.RedeemFor(tok, "worker-a", digest); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Enroll(tok, "worker-a", csr, cluster.Node{AgentVersion: version.Version}); err != nil {
		t.Fatalf("complete interrupted join: %v", err)
	}
	if _, err := m.Nodes.Get("worker-a"); err != nil {
		t.Errorf("node not registered: %v", err)
	}
	// With another key it stays refused.
	tok2, _ := m.IssueEnrollmentToken(time.Hour)
	_, csrB, _ := worker.GenerateCSR("worker-b")
	if _, err := m.Tokens.RedeemFor(tok2, "worker-b", "other-key"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Enroll(tok2, "worker-b", csrB, cluster.Node{AgentVersion: version.Version}); !errors.Is(err, enroll.ErrRedeemed) {
		t.Errorf("interrupted join resumed with another key: %v", err)
	}
}

// A name that is not a valid node name is refused before the token is
// redeemed, even when the CSR's common name matches it.
func TestEnrollRejectsInvalidNodeName(t *testing.T) {
	m, err := Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	token, _ := m.IssueEnrollmentToken(time.Hour)
	for _, name := range []string{"../evil", "a/b", "Worker-A", ""} {
		_, csrPEM, _ := worker.GenerateCSR(name)
		if _, err := m.Enroll(token, name, csrPEM, cluster.Node{AgentVersion: version.Version}); err == nil || !strings.Contains(err.Error(), "node name") {
			t.Errorf("%q: err = %v", name, err)
		}
	}
	_, csr, _ := worker.GenerateCSR("worker-a")
	if _, err := m.Enroll(token, "worker-a", csr, cluster.Node{AgentVersion: version.Version}); err != nil {
		t.Errorf("token spent by refused names: %v", err)
	}
}
