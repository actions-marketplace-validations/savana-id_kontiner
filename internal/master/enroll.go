package master

import (
	"errors"
	"fmt"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/store"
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
// The token is redeemed only after the pre-checks pass. If registration were to
// fail after the redeem (it is guarded by a prior existence check), the worker
// would need a fresh token — acceptable for the MVP.
func (m *Master) Enroll(token, nodeName string, csrPEM []byte, node cluster.Node) (EnrollResult, error) {
	cn, err := ca.VerifyCSR(csrPEM)
	if err != nil {
		return EnrollResult{}, err
	}
	if cn != nodeName {
		return EnrollResult{}, fmt.Errorf("enroll: CSR common name %q does not match node name %q", cn, nodeName)
	}
	if _, err := m.Nodes.Get(nodeName); err == nil {
		return EnrollResult{}, fmt.Errorf("enroll: node %q already registered", nodeName)
	} else if !errors.Is(err, store.ErrNotFound) {
		return EnrollResult{}, err
	}

	if _, err := m.Tokens.Redeem(token, nodeName); err != nil {
		return EnrollResult{}, err
	}
	certPEM, err := m.CA.SignClientCSR(csrPEM)
	if err != nil {
		return EnrollResult{}, err
	}
	node.Name = nodeName
	if err := m.Nodes.Register(node); err != nil {
		return EnrollResult{}, err
	}
	return EnrollResult{
		ClientCertPEM: certPEM,
		CACertPEM:     m.CA.CertPEM(),
		Node:          node,
	}, nil
}
