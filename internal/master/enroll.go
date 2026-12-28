package master

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"github.com/savana-id/kontiner/internal/enroll"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/store"
	"github.com/savana-id/kontiner/internal/version"
)

// EnrollResult is what a successfully enrolled worker receives: its signed
// client certificate and the cluster CA certificate, for mutual TLS, plus the
// registered node record.
type EnrollResult struct {
	ClientCertPEM []byte
	CACertPEM     []byte
	Node          cluster.Node
}

// Enroll registers a joining worker. It verifies the CSR's common name matches
// nodeName, refuses a name that is already registered, redeems the one-time
// enrollment token, signs the worker's CSR into a client certificate, and
// records the node. node carries the worker's advertised capacity/labels; its
// Name is set from nodeName.
//
// The token is redeemed only after the pre-checks pass, and records the
// digest of the CSR's public key. A join whose response was lost can be
// retried with the same token, name, and key: while the token has not expired
// and the node has never reported (so it never received its certificate), the
// CSR is signed again. The same path completes a join interrupted between
// redeeming the token and registering the node.
func (m *Master) Enroll(token, nodeName string, csrPEM []byte, node cluster.Node) (EnrollResult, error) {
	if nodeName == cluster.SystemWorkerName {
		return EnrollResult{}, errors.New("reserved worker name requires local master bootstrap")
	}
	node.SystemWorker = false
	if err := cluster.ValidateNodeName(nodeName); err != nil {
		return EnrollResult{}, fmt.Errorf("enroll: %w", err)
	}
	cn, err := ca.VerifyCSR(csrPEM)
	if err != nil {
		return EnrollResult{}, err
	}
	if cn != nodeName {
		return EnrollResult{}, fmt.Errorf("enroll: CSR common name %q does not match node name %q", cn, nodeName)
	}
	if err := version.CheckSkew(m.Version, node.AgentVersion); err != nil {
		return EnrollResult{}, fmt.Errorf("enroll: %w", err)
	}
	digest, err := csrKeyDigest(csrPEM)
	if err != nil {
		return EnrollResult{}, err
	}
	existing, err := m.Nodes.Get(nodeName)
	registered := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return EnrollResult{}, err
	}
	if registered {
		// Only a retry of the very same join may proceed.
		if !existing.LastHeartbeat.IsZero() {
			return EnrollResult{}, fmt.Errorf("enroll: node %q already registered", nodeName)
		}
		if _, err := m.Tokens.Resume(token, nodeName, digest); err != nil {
			return EnrollResult{}, fmt.Errorf("enroll: node %q already registered", nodeName)
		}
	} else if _, err := m.Tokens.RedeemFor(token, nodeName, digest); err != nil {
		if !errors.Is(err, enroll.ErrRedeemed) {
			return EnrollResult{}, err
		}
		// Redeemed earlier for this node and key, but never registered.
		if _, rerr := m.Tokens.Resume(token, nodeName, digest); rerr != nil {
			return EnrollResult{}, err
		}
	}
	certPEM, err := m.CA.SignClientCSR(csrPEM)
	if err != nil {
		return EnrollResult{}, err
	}
	node.Name = nodeName
	if registered {
		node = existing
	} else if err := m.Nodes.Register(node); err != nil {
		return EnrollResult{}, err
	}
	return EnrollResult{
		ClientCertPEM: certPEM,
		CACertPEM:     m.CA.CertPEM(),
		Node:          node,
	}, nil
}

// csrKeyDigest identifies the key in a CSR.
func csrKeyDigest(csrPEM []byte) (string, error) {
	b, _ := pem.Decode(csrPEM)
	if b == nil {
		return "", errors.New("enroll: invalid CSR PEM")
	}
	csr, err := x509.ParseCertificateRequest(b.Bytes)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(csr.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:]), nil
}

// Renew rotates an enrolled worker's client certificate. The worker
// authenticates with its current certificate (presentedCertPEM, from the mTLS
// handshake) and sends a CSR for a new key. The node must still be registered
// and must not be fenced: a fenced worker cannot extend its credentials and
// must re-establish trust through unfencing first.
func (m *Master) Renew(presentedCertPEM, csrPEM []byte, now time.Time) (EnrollResult, error) {
	certPEM, name, err := m.CA.SignRenewal(presentedCertPEM, csrPEM, now)
	if err != nil {
		return EnrollResult{}, err
	}
	node, err := m.Nodes.Get(name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return EnrollResult{}, fmt.Errorf("%w: node %q is not registered", ca.ErrRenewalDenied, name)
		}
		return EnrollResult{}, err
	}
	if node.Fenced {
		return EnrollResult{}, fmt.Errorf("%w: node %q is fenced", ca.ErrRenewalDenied, name)
	}
	return EnrollResult{ClientCertPEM: certPEM, CACertPEM: m.CA.CertPEM(), Node: node}, nil
}

// ReportAgentVersion records the version a worker agent reports when it
// (re)connects, e.g. after an upgrade. An incompatible worker is recorded and
// cordoned so it takes no new assignments; the error tells the agent why.
// ReportStatus records a worker's periodic report atomically with its fencing
// check (see cluster.NodeRegistry.ApplyReport). An incompatible agent version
// cordons the node in the same write and is returned as an error.
func (m *Master) ReportStatus(name string, rep cluster.Report) (cluster.Node, error) {
	skew := version.CheckSkew(m.Version, rep.AgentVersion)
	rep.Incompatible = skew != nil
	report := func() (cluster.Node, error) { return m.Nodes.ApplyReport(name, rep) }
	var n cluster.Node
	var err error
	if rep.Incompatible {
		n, err = m.changeNode(report) // it cordons the node
	} else {
		n, err = report()
	}
	if err != nil {
		return n, err
	}
	return n, skew
}

func (m *Master) ReportAgentVersion(name, agentVersion string) error {
	if _, err := m.Nodes.SetAgentVersion(name, agentVersion); err != nil {
		return err
	}
	if err := version.CheckSkew(m.Version, agentVersion); err != nil {
		if _, cerr := m.CordonNode(name); cerr != nil {
			return errors.Join(err, cerr)
		}
		return err
	}
	return nil
}
