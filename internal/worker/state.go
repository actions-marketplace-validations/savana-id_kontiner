package worker

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// State is the persistent identity and mode of a worker. It is created on the
// worker's first start and reused afterwards so the node ID is stable.
type State struct {
	NodeID     string `json:"nodeID"`
	NodeName   string `json:"nodeName,omitempty"`
	Standalone bool   `json:"standalone"`
}

func statePath(root string) string { return filepath.Join(root, "worker.json") }

// LoadOrInitState reads the worker state, creating it with a fresh node ID on
// first run. An existing state file is returned unchanged.
func LoadOrInitState(root, nodeName string, standalone bool) (State, error) {
	path := statePath(root)
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		var s State
		if err := json.Unmarshal(b, &s); err != nil {
			return State{}, err
		}
		return s, nil
	case errors.Is(err, fs.ErrNotExist):
		id, err := newID()
		if err != nil {
			return State{}, err
		}
		s := State{NodeID: id, NodeName: nodeName, Standalone: standalone}
		if err := saveState(path, s); err != nil {
			return State{}, err
		}
		return s, nil
	default:
		return State{}, err
	}
}

func saveState(path string, s State) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

func newID() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}
