package podnet

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
)

// IPAM hands out the addresses of one worker subnet, one per instance, and
// keeps the leases on disk so an address is never given twice, even across
// agent restarts. The gateway (first host) and broadcast are never leased.
type IPAM struct {
	path string
	mu   sync.Mutex
	st   ipamState
}

type ipamState struct {
	Subnet string            `json:"subnet"`
	Leases map[string]string `json:"leases"` // address -> instance ID
}

// OpenIPAM loads the leases kept in path (created on first save).
func OpenIPAM(path string) (*IPAM, error) {
	m := &IPAM{path: path, st: ipamState{Leases: map[string]string{}}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &m.st); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if m.st.Leases == nil {
		m.st.Leases = map[string]string{}
	}
	return m, nil
}

// SetSubnet sets the subnet leases come from. Leases of another subnet are
// dropped: their instances cannot be on this bridge any more.
func (m *IPAM) SetSubnet(subnet netip.Prefix) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.st.Subnet == subnet.String() {
		return nil
	}
	m.st.Subnet, m.st.Leases = subnet.String(), map[string]string{}
	return m.save()
}

// Allocate returns the address leased to id, leasing the lowest free one.
func (m *IPAM) Allocate(id string) (netip.Addr, netip.Prefix, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	subnet, err := netip.ParsePrefix(m.st.Subnet)
	if err != nil {
		return netip.Addr{}, netip.Prefix{}, errors.New("no network yet: the worker has not received its subnet from the master")
	}
	for ip, holder := range m.st.Leases {
		if holder == id {
			a, err := netip.ParseAddr(ip)
			return a, subnet, err
		}
	}
	for a := Gateway(subnet).Next(); subnet.Contains(a); a = a.Next() {
		if !subnet.Contains(a.Next()) {
			break // the broadcast address
		}
		if _, taken := m.st.Leases[a.String()]; !taken {
			m.st.Leases[a.String()] = id
			if err := m.save(); err != nil {
				delete(m.st.Leases, a.String())
				return netip.Addr{}, netip.Prefix{}, err
			}
			return a, subnet, nil
		}
	}
	return netip.Addr{}, netip.Prefix{}, fmt.Errorf("subnet %s is full", subnet)
}

// Release frees id's address, if it has one.
func (m *IPAM) Release(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for ip, holder := range m.st.Leases {
		if holder == id {
			delete(m.st.Leases, ip)
			if err := m.save(); err != nil {
				m.st.Leases[ip] = holder
				return err
			}
		}
	}
	return nil
}

// Lease returns id's address, if leased.
func (m *IPAM) Lease(id string) (netip.Addr, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for ip, holder := range m.st.Leases {
		if holder == id {
			a, err := netip.ParseAddr(ip)
			return a, err == nil
		}
	}
	return netip.Addr{}, false
}

func (m *IPAM) save() error {
	if err := os.MkdirAll(filepath.Dir(m.path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m.st, "", "  ")
	if err != nil {
		return err
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.path)
}
