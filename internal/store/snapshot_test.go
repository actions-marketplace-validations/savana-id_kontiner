package store

import (
	"bytes"
	"strings"
	"testing"
)

func TestSnapshotRestoreRoundTrip(t *testing.T) {
	m := NewMemKV()
	if _, err := m.Put("a", []byte("1"), 0); err != nil {
		t.Fatal(err)
	}
	rev, err := m.Put("b", []byte("2"), 0)
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := m.Snapshot(&buf); err != nil {
		t.Fatal(err)
	}

	restored := NewMemKV()
	if err := restored.Restore(&buf); err != nil {
		t.Fatal(err)
	}

	for _, k := range []string{"a", "b"} {
		orig, _ := m.Get(k)
		got, err := restored.Get(k)
		if err != nil {
			t.Fatalf("restored Get(%q): %v", k, err)
		}
		if string(got.Value) != string(orig.Value) || got.Revision != orig.Revision {
			t.Errorf("restored %q = %+v, want %+v", k, got, orig)
		}
	}

	// Revision counter is preserved: a create-only Put on an existing key still
	// conflicts, and CAS with the restored revision succeeds.
	if _, err := restored.Put("b", []byte("x"), 0); err != ErrConflict {
		t.Errorf("create-only on restored existing key = %v, want ErrConflict", err)
	}
	if _, err := restored.Put("b", []byte("3"), rev); err != nil {
		t.Errorf("CAS with restored revision failed: %v", err)
	}
}

func TestRestoreBumpsEpoch(t *testing.T) {
	m := NewMemKV()
	_, _ = m.Put("a", []byte("1"), 0)
	var buf bytes.Buffer
	if err := m.Snapshot(&buf); err != nil {
		t.Fatal(err)
	}
	dst := NewMemKV()
	before := dst.Epoch()
	if err := dst.Restore(&buf); err != nil {
		t.Fatal(err)
	}
	if dst.Epoch() <= before {
		t.Errorf("epoch not advanced: before=%d after=%d", before, dst.Epoch())
	}
}

func TestRestoreRejectsCorruptSnapshot(t *testing.T) {
	m := NewMemKV()
	_, _ = m.Put("a", []byte("1"), 0)
	var buf bytes.Buffer
	_ = m.Snapshot(&buf)

	// Flip part of the body so the checksum no longer matches.
	tampered := strings.Replace(buf.String(), `"rev":1`, `"rev":2`, 1)
	if tampered == buf.String() {
		t.Fatal("test setup: expected to tamper the snapshot body")
	}
	if err := NewMemKV().Restore(strings.NewReader(tampered)); err != ErrSnapshotCorrupt {
		t.Errorf("corrupt restore = %v, want ErrSnapshotCorrupt", err)
	}
}

func TestRestoreRejectsBadVersion(t *testing.T) {
	bad := `{"version":999,"checksum":"x","body":{"epoch":0,"rev":0,"items":{}}}`
	if err := NewMemKV().Restore(strings.NewReader(bad)); err != ErrSnapshotVersion {
		t.Errorf("bad version restore = %v, want ErrSnapshotVersion", err)
	}
}

func TestRestoreReplacesContents(t *testing.T) {
	src := NewMemKV()
	_, _ = src.Put("keep", []byte("v"), 0)
	var buf bytes.Buffer
	_ = src.Snapshot(&buf)

	dst := NewMemKV()
	_, _ = dst.Put("stale", []byte("old"), 0)
	if err := dst.Restore(&buf); err != nil {
		t.Fatal(err)
	}
	if _, err := dst.Get("stale"); err != ErrNotFound {
		t.Error("restore should replace prior contents")
	}
	if _, err := dst.Get("keep"); err != nil {
		t.Errorf("restored key missing: %v", err)
	}
}
