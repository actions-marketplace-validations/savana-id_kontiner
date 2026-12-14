package service

import (
	"reflect"
	"testing"
)

func TestFQDN(t *testing.T) {
	s := Service{Name: "notes", Port: 8080}
	if got := s.FQDN(); got != "notes.svc.kontiner.internal" {
		t.Errorf("FQDN = %q", got)
	}
}

func TestBackendsReadyAndCurrentGenerationOnly(t *testing.T) {
	eps := []Endpoint{
		{Instance: "i1", WorkerIP: "10.0.0.2", Port: 30001, Generation: 5, Ready: true},
		{Instance: "i2", WorkerIP: "10.0.0.3", Port: 30002, Generation: 5, Ready: false}, // not ready
		{Instance: "i3", WorkerIP: "10.0.0.4", Port: 30003, Generation: 4, Ready: true},  // old generation
		{Instance: "i4", WorkerIP: "10.0.0.5", Port: 30004, Generation: 5, Ready: true},
	}
	got := Backends(eps, 5)
	want := []string{"10.0.0.2:30001", "10.0.0.5:30004"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Backends = %v, want %v", got, want)
	}
}

func TestHasBackendsFalseMeans503(t *testing.T) {
	eps := []Endpoint{
		{Instance: "i1", WorkerIP: "10.0.0.2", Port: 30001, Generation: 4, Ready: true}, // only old gen
	}
	if HasBackends(eps, 5) {
		t.Error("no current-generation ready endpoints should mean no backends (503)")
	}
}
