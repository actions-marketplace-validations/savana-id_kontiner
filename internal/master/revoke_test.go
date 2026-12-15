package master

import (
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/store"
)

func certAt(t *testing.T, name string, issued time.Time) *x509.Certificate {
	t.Helper()
	nb := issued.Add(-ca.Backdate).Truncate(time.Second) // as the CA writes it
	return &x509.Certificate{SerialNumber: big.NewInt(nb.Unix()), NotBefore: nb, NotAfter: nb.Add(time.Hour), Subject: pkixName(name)}
}

func TestRevokeNameCutOff(t *testing.T) {
	kv := store.NewMemKV()
	at := time.Date(2026, 12, 15, 10, 0, 0, 700e6, time.UTC)
	r, err := RevokeName(kv, "alice", "lost laptop", at)
	if err != nil {
		t.Fatal(err)
	}
	rs, _ := ListRevocations(kv)
	set := NewRevocationSet(rs)
	for _, c := range []struct {
		issued  time.Time
		revoked bool
	}{
		{at.Add(-24 * time.Hour), true},
		{at, true}, // the same second
		{at.Truncate(time.Second).Add(time.Second), false}, // the next second
		{at.Add(time.Hour), false},
	} {
		if got, _ := set.Revoked(certAt(t, "alice", c.issued)); got != c.revoked {
			t.Errorf("issued %s: revoked=%v, want %v", c.issued.Format(time.RFC3339Nano), got, c.revoked)
		}
	}
	if want := at.Truncate(time.Second).Add(time.Second); !r.IssuedFrom().Equal(want) {
		t.Errorf("IssuedFrom %s, want %s", r.IssuedFrom(), want)
	}
	if got, _ := set.Revoked(certAt(t, "bob", at)); got {
		t.Error("another identity revoked")
	}
}

func TestRevokeRealCertificatesAndPrune(t *testing.T) {
	kv := store.NewMemKV()
	authority, err := ca.Generate("test-ca")
	if err != nil {
		t.Fatal(err)
	}
	parse := func(p []byte) *x509.Certificate {
		b, _ := pem.Decode(p)
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	p1, _, _ := authority.IssueClientFor("alice", ca.RoleOperator, time.Hour)
	p2, _, _ := authority.IssueClientFor("alice", ca.RoleOperator, time.Hour)
	c1, c2 := parse(p1), parse(p2)
	if _, err := RevokeCertificate(kv, c1, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	rs, _ := ListRevocations(kv)
	set := NewRevocationSet(rs)
	if got, _ := set.Revoked(c1); !got {
		t.Error("revoked serial accepted")
	}
	if got, _ := set.Revoked(c2); got {
		t.Error("another certificate of the identity refused")
	}
	// Once the certificate has expired, its record can go.
	if err := PruneRevocations(kv, c1.NotAfter.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if rs, _ := ListRevocations(kv); len(rs) != 0 {
		t.Errorf("expired serial record kept: %+v", rs)
	}
	// A name revocation issued just now covers a certificate issued just now.
	r, _ := RevokeName(kv, "alice", "", time.Now())
	rs, _ = ListRevocations(kv)
	if got, _ := NewRevocationSet(rs).Revoked(c2); !got {
		t.Errorf("certificate issued before the revocation accepted (cut-off %s, NotBefore %s)", r.Before, c2.NotBefore)
	}
}

func pkixName(cn string) pkix.Name { return pkix.Name{CommonName: cn} }

// failingKV cannot be read.
type failingKV struct{ store.KV }

func (failingKV) List(string) (map[string]store.Item, error) {
	return nil, errors.New("etcd unavailable")
}

func TestUnreadableRevocationsRefuseEveryone(t *testing.T) {
	m := &Master{KV: failingKV{}}
	cert := certAt(t, "alice", time.Now())
	if revoked, _, err := m.Revoked(cert, time.Now()); err == nil || !revoked {
		t.Errorf("unreadable revocation list: revoked=%v err=%v", revoked, err)
	}
}
