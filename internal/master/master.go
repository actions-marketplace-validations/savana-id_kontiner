// Package master bootstraps the Kontiner control plane's local state: the
// data-directory layout, the cluster CA, and the enrollment token store.
// Running etcd and the API as bootstrap containers is a separate runtime
// concern (like the registry) and is not handled here.
package master

import (
	"errors"
	"fmt"
	"github.com/savana-id/kontiner/internal/hpa"
	"github.com/savana-id/kontiner/internal/version"
	"github.com/savana-id/kontiner/internal/vertical"
	"io"
	"path/filepath"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/enroll"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

const caCommonName = "kontiner-ca"

// MaxTokenTTL caps how long an enrollment token may be valid.
const MaxTokenTTL = 24 * time.Hour

// Master holds the bootstrapped control-plane state.
type Master struct {
	DataDir    string
	CA         *ca.CA
	Tokens     *enroll.Store
	Nodes      *cluster.NodeRegistry
	Operations *operation.Store
	// KV is the control-plane store backing the registries above.
	KV store.KV
	// Autoscaler holds HPA evaluations for metrics. Nil until the scaling
	// controller runs; metrics then omit HPA series.
	Autoscaler *hpa.Autoscaler
	// Vertical holds the latest vertical recommendations for display. Nil
	// until the recommendation controller runs.
	Vertical *vertical.Board
	// Version is the master's build version for the worker skew check.
	// Bootstrap sets it to version.Version.
	Version string
	// CACreated reports whether this bootstrap created the CA (vs. loaded one).
	CACreated bool
}

func pkiDir(dataDir string) string     { return filepath.Join(dataDir, "master", "pki") }
func tokensPath(dataDir string) string { return filepath.Join(dataDir, "master", "tokens.json") }
func statePath(dataDir string) string  { return filepath.Join(dataDir, "master", "state.json") }

// OpenAuthority loads only the CA and the enrollment token store, without
// the control-plane state, so offline commands (issuing identities and
// tokens) work while `master serve` holds the state. The token store has its
// own cross-process lock. Bootstrap must have run first.
func OpenAuthority(dataDir string) (*Master, error) {
	authority, existed, err := ca.LoadFrom(pkiDir(dataDir))
	if err != nil {
		return nil, err
	}
	if !existed {
		return nil, fmt.Errorf("no cluster CA in %s: run `kontiner master init` first", pkiDir(dataDir))
	}
	return &Master{DataDir: dataDir, CA: authority, Tokens: enroll.NewStore(tokensPath(dataDir)), Version: version.Version}, nil
}

// Close releases the control-plane state (and its single-writer lock).
func (m *Master) Close() error {
	if c, ok := m.KV.(interface{ Close() error }); ok {
		return c.Close()
	}
	return nil
}

// Backup writes a verified copy of the control-plane state to w. It works
// while the master runs. The CA and tokens are backed up separately (see
// docs/setup-master.md): the CA key never goes into the state backup.
func Backup(dataDir string, w io.Writer) error { return store.BackupFile(statePath(dataDir), w) }

// Restore replaces the control-plane state from a backup while the master is
// stopped, and returns the new control-plane epoch.
func Restore(dataDir string, r io.Reader) (int64, error) {
	return store.RestoreFile(statePath(dataDir), r)
}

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
	// Single-node state persisted to one file so a restarted master keeps its
	// nodes and operations; the etcd-backed KV replaces it for HA.
	kv, err := store.OpenFileKV(statePath(dataDir))
	if errors.Is(err, store.ErrLocked) {
		return nil, fmt.Errorf("%w: stop it, or use the API", err)
	}
	if err != nil {
		return nil, err
	}
	return &Master{
		DataDir:    dataDir,
		CA:         authority,
		Tokens:     enroll.NewStore(tokensPath(dataDir)),
		Nodes:      cluster.NewNodeRegistry(kv),
		Operations: operation.NewStore(kv),
		KV:         kv,
		CACreated:  created,
		Version:    version.Version,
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
