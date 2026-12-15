package master

import (
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/store"
)

// Client identities are revoked in the control-plane state, so every API
// listener refuses them at once (within RevocationRefresh):
//
//   - by name: every certificate issued to that name (its common name) up
//     to the revocation, i.e. with NotBefore before Before. Certificates
//     issued later, such as a rotated replacement, are not affected.
//   - by serial: one certificate.
//
// Records are written on the master host (the private admin path) with
// `kt master user revoke|rotate`.

const revokedPrefix = "revoked/"

// Revocation is one revocation record.
type Revocation struct {
	// Name revokes every certificate for this common name with NotBefore
	// before Before.
	Name   string    `json:"name,omitempty"`
	Before time.Time `json:"before,omitempty"`
	// Serial (hex) revokes one certificate.
	Serial string `json:"serial,omitempty"`
	// NotAfter is when a serial-revoked certificate expires anyway: the
	// record can be dropped after that.
	NotAfter  time.Time `json:"notAfter,omitempty"`
	RevokedAt time.Time `json:"revokedAt"`
	Reason    string    `json:"reason,omitempty"`
}

// IssuedFrom is when a certificate must be issued not to be revoked by a
// name revocation.
func (r Revocation) IssuedFrom() time.Time { return r.Before.Add(ca.Backdate) }

func revokedNameKey(name string) string { return revokedPrefix + "name/" + name }
func revokedSerialKey(serial string) string {
	return revokedPrefix + "serial/" + strings.ToLower(serial)
}

// RevokeName revokes every certificate issued to name until now. Before is
// compared with NotBefore, which the CA sets ca.Backdate before the issue
// time, with one-second precision: every certificate issued up to the end of
// this second is revoked, one issued from IssuedFrom on is not.
func RevokeName(kv store.KV, name, reason string, now time.Time) (Revocation, error) {
	if name == "" {
		return Revocation{}, errors.New("master: a name is required")
	}
	r := Revocation{Name: name, Before: now.UTC().Truncate(time.Second).Add(time.Second - ca.Backdate), RevokedAt: now.UTC(), Reason: reason}
	return r, putRevocation(kv, revokedNameKey(name), r)
}

// RevokeCertificate revokes one certificate by its serial.
func RevokeCertificate(kv store.KV, cert *x509.Certificate, reason string, now time.Time) (Revocation, error) {
	r := Revocation{Name: cert.Subject.CommonName, Serial: cert.SerialNumber.Text(16), NotAfter: cert.NotAfter.UTC(),
		RevokedAt: now.UTC(), Reason: reason}
	return r, putRevocation(kv, revokedSerialKey(r.Serial), r)
}

func putRevocation(kv store.KV, key string, r Revocation) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = kv.Put(key, raw, -1)
	return err
}

// ListRevocations returns every revocation record, names first.
func ListRevocations(kv store.KV) ([]Revocation, error) {
	items, err := kv.List(revokedPrefix)
	if err != nil {
		return nil, err
	}
	out := make([]Revocation, 0, len(items))
	for _, it := range items {
		var r Revocation
		if err := json.Unmarshal(it.Value, &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].Serial == "") != (out[j].Serial == "") {
			return out[i].Serial == ""
		}
		return out[i].Name+out[i].Serial < out[j].Name+out[j].Serial
	})
	return out, nil
}

// RevocationSet answers whether a certificate is revoked.
type RevocationSet struct {
	names   map[string]time.Time
	serials map[string]bool
}

// NewRevocationSet indexes records.
func NewRevocationSet(rs []Revocation) RevocationSet {
	s := RevocationSet{names: map[string]time.Time{}, serials: map[string]bool{}}
	for _, r := range rs {
		if r.Serial != "" {
			s.serials[strings.ToLower(r.Serial)] = true
		} else if r.Name != "" {
			s.names[r.Name] = r.Before
		}
	}
	return s
}

// Revoked reports whether cert is revoked, and why.
func (s RevocationSet) Revoked(cert *x509.Certificate) (bool, string) {
	if s.serials[cert.SerialNumber.Text(16)] {
		return true, "certificate revoked"
	}
	if before, ok := s.names[cert.Subject.CommonName]; ok && cert.NotBefore.Before(before) {
		return true, fmt.Sprintf("identity %s revoked (certificates issued before %s)", cert.Subject.CommonName, before.Add(ca.Backdate).Format(time.RFC3339))
	}
	return false, ""
}

// RevocationRefresh is how stale the API's view of revocations may be.
var RevocationRefresh = 2 * time.Second

// revocationCache keeps the revocation set, reloaded at most every
// RevocationRefresh. A failed reload refuses everyone until it succeeds:
// an unknown revocation list must not let a revoked identity in.
type revocationCache struct {
	mu     sync.Mutex
	set    RevocationSet
	loaded time.Time
	err    error
}

// Revoked reports whether the API must refuse cert. err is set when the
// revocation list cannot be read.
func (m *Master) Revoked(cert *x509.Certificate, now time.Time) (bool, string, error) {
	c := &m.revocations
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loaded.IsZero() || now.Sub(c.loaded) >= RevocationRefresh || now.Before(c.loaded) {
		rs, err := ListRevocations(m.KV)
		c.err = err
		if err == nil {
			c.set, c.loaded = NewRevocationSet(rs), now
		}
	}
	if c.err != nil {
		return true, "", c.err
	}
	revoked, why := c.set.Revoked(cert)
	return revoked, why, nil
}

// PruneRevocations drops serial records for certificates that have expired.
func PruneRevocations(kv store.KV, now time.Time) error {
	items, err := kv.List(revokedPrefix + "serial/")
	if err != nil {
		return err
	}
	for k, it := range items {
		var r Revocation
		if json.Unmarshal(it.Value, &r) == nil && !r.NotAfter.IsZero() && now.After(r.NotAfter) {
			if err := kv.Delete(k, it.Revision); err != nil && !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
	}
	return nil
}
