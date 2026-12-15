package master

import (
	"errors"
	"fmt"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/store"
	"github.com/savana-id/kontiner/internal/version"
)

// EnrollSystemWorker uses local access to the CA and the running master's
// store. Public enrollment tokens cannot register the dedicated worker name.
func (m *Master) EnrollSystemWorker(opts StoreOptions, csr []byte, node cluster.Node) ([]byte, error) {
	name, err := ca.VerifyCSR(csr)
	if err != nil {
		return nil, err
	}
	if name != cluster.SystemWorkerName {
		return nil, errors.New("invalid system worker CSR name")
	}
	if err := version.CheckSkew(m.Version, node.AgentVersion); err != nil {
		return nil, err
	}
	digest, err := csrKeyDigest(csr)
	if err != nil {
		return nil, err
	}
	var kv *store.EtcdKV
	if len(opts.EtcdEndpoints) == 0 {
		kv, err = store.DialEmbedded(etcdDir(m.DataDir), "")
	} else {
		kv, err = store.OpenEtcd(opts.etcd(m.DataDir))
	}
	if err != nil {
		return nil, fmt.Errorf("connect to master store: %w", err)
	}
	defer kv.Close()
	nodes := cluster.NewNodeRegistry(kv)
	existing, err := nodes.Get(name)
	if err == nil {
		if !existing.SystemWorker || !existing.LastHeartbeat.IsZero() || existing.Fenced {
			return nil, errors.New("system worker already registered; retain its original worker data directory")
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	// Reserve the key before registering the node. A retry after an interrupted
	// bootstrap may finish with the same key, never with a different one.
	const key = "system-worker-enrollment-key"
	if _, err := kv.Put(key, []byte(digest), 0); errors.Is(err, store.ErrConflict) {
		bound, err := kv.Get(key)
		if err != nil {
			return nil, err
		}
		if string(bound.Value) != digest {
			return nil, errors.New("system worker enrollment is bound to a different key; retain its original worker data directory")
		}
	} else if err != nil {
		return nil, err
	}
	if existing.Name == "" {
		node.Name, node.SystemWorker = name, true
		if err := nodes.Register(node); err != nil {
			return nil, err
		}
	}
	return m.CA.SignClientCSR(csr)
}
