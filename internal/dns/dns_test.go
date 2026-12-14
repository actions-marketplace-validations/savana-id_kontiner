package dns

import "testing"

func TestZoneSetResolveRecords(t *testing.T) {
	z := NewZone()
	z.Set("notes.svc.kontiner.internal", "10.0.0.1")
	z.Set("api.svc.kontiner.internal", "10.0.0.1")
	z.Set("notes.svc.kontiner.internal", "10.0.0.2") // replace

	if got, ok := z.Resolve("notes.svc.kontiner.internal"); !ok || got != "10.0.0.2" {
		t.Errorf("resolve notes = %q, %v", got, ok)
	}
	if _, ok := z.Resolve("missing"); ok {
		t.Error("missing name should not resolve")
	}

	recs := z.Records()
	if len(recs) != 2 || recs[0].Name != "api.svc.kontiner.internal" {
		t.Errorf("records = %+v, want 2 sorted", recs)
	}
}
