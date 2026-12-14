// Package master bootstraps the Kontiner control plane's local state: the
// data-directory layout, the cluster CA, and the enrollment token store.
// Running etcd and the API as bootstrap containers is a separate runtime
// concern (like the registry) and is not handled here.
package master

import (
	"fmt"
	"path/filepath"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/enroll"
	"github.com/savana-id/kontiner/internal/store"
)

const caCommonName = "kontiner-ca"

// MaxTokenTTL caps how long an enrollment token may be valid.
const MaxTokenTTL = 24 * time.Hour

// Master holds the bootstrapped control-plane state.
type Master struct {
	DataDir string
	CA      *ca.CA
	Tokens  *enroll.Store
	Nodes   *cluster.NodeRegistry
	// CACreated reports whether this bootstrap created the CA (vs. loaded one).
	CACreated bool
}

func pkiDir(dataDir string) string     { return filepath.Join(dataDir, "master", "pki") }
func tokensPath(dataDir string) string { return filepath.Join(dataDir, "master", "tokens.json") }

// Bootstrap prepares the master data directory, loading the cluster CA if one
// exists or creating and persisting it otherwise, and opens the enrollment
// token store. It is idempotent: a second call reuses the existing CA.
func Bootstrap(dataDir string) (*Master, error) {
	authority, existed, err := ca.LoadFrom(pkiDir(dataDir))
	if err != nil {
		return nil, err
	}
	created := false
	if !existed {
		authority, err = ca.Generate(caCommonName)
		if err != nil {
			return nil, err
		}
		if err := authority.SaveTo(pkiDir(dataDir)); err != nil {
			return nil, err
		}
		created = true
	}
	// The node registry is backed by an in-memory KV for now; an etcd-backed
	// KV replaces it when the control plane runs as a long-lived process.
	return &Master{
		DataDir:   dataDir,
		CA:        authority,
		Tokens:    enroll.NewStore(tokensPath(dataDir)),
		Nodes:     cluster.NewNodeRegistry(store.NewMemKV()),
		CACreated: created,
	}, nil
}

// IssueEnrollmentToken issues a one-time worker enrollment token valid for ttl
// and returns the token string ("id.secret"). ttl must be positive and at most
// MaxTokenTTL.
func (m *Master) IssueEnrollmentToken(ttl time.Duration) (string, error) {
	if ttl <= 0 {
		return "", fmt.Errorf("token ttl must be positive")
	}
	if ttl > MaxTokenTTL {
		return "", fmt.Errorf("token ttl %s exceeds maximum %s", ttl, MaxTokenTTL)
	}
	tokenString, _, err := m.Tokens.Issue(ttl)
	return tokenString, err
}
