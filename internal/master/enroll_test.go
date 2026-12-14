package master

import (
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/worker"
)

// TestEnrollEndToEnd walks the full join handshake in-process: the worker makes
// a key+CSR, the master redeems the token, signs the cert, and registers the
// node; the signed cert verifies against the CA and the node is listable.
func TestEnrollEndToEnd(t *testing.T) {
	m, err := Bootstrap(t.TempDir())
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

	node := cluster.Node{Arch: "amd64", Allocatable: cluster.Resources{CPUMillis: 4000, MemBytes: 8 << 30}}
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
	if _, err := m.Enroll(token, "worker-c", csr2, cluster.Node{}); err == nil {
		t.Error("reusing a redeemed token should fail")
	}
}

func TestEnrollCNMismatch(t *testing.T) {
	m, err := Bootstrap(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	token, _ := m.IssueEnrollmentToken(time.Hour)
	_, csrPEM, _ := worker.GenerateCSR("worker-a")

	// CSR is for worker-a but we claim worker-b: identity mismatch.
	if _, err := m.Enroll(token, "worker-b", csrPEM, cluster.Node{}); err == nil {
		t.Error("CN/nodeName mismatch should fail")
	}
	// Token must not have been redeemed by the failed attempt.
	_, csrB, _ := worker.GenerateCSR("worker-b")
	if _, err := m.Enroll(token, "worker-b", csrB, cluster.Node{}); err != nil {
		t.Errorf("token should still be valid after a pre-redeem failure: %v", err)
	}
}

func TestEnrollDuplicateNodeRejectedBeforeRedeem(t *testing.T) {
	m, err := Bootstrap(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t1, _ := m.IssueEnrollmentToken(time.Hour)
	_, csr1, _ := worker.GenerateCSR("worker-a")
	if _, err := m.Enroll(t1, "worker-a", csr1, cluster.Node{}); err != nil {
		t.Fatal(err)
	}

	// A second enrollment for the same node name is refused, and the second
	// token is not consumed (duplicate checked before redeem).
	t2, _ := m.IssueEnrollmentToken(time.Hour)
	_, csr1b, _ := worker.GenerateCSR("worker-a")
	if _, err := m.Enroll(t2, "worker-a", csr1b, cluster.Node{}); err == nil {
		t.Error("duplicate node registration should fail")
	}
	// t2 still valid for a different node.
	_, csrNew, _ := worker.GenerateCSR("worker-d")
	if _, err := m.Enroll(t2, "worker-d", csrNew, cluster.Node{}); err != nil {
		t.Errorf("token should remain valid after duplicate-node rejection: %v", err)
	}
}
