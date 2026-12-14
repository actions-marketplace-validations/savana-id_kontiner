// Package service models Kontiner Services: a stable private name and the set
// of ready instance endpoints behind it. Only ready instances of the current
// placement generation serve traffic, so a superseded or not-yet-ready instance
// never receives requests.
package service

import (
	"net"
	"sort"
	"strconv"
)

// Domain is the private DNS domain for Services.
const Domain = "svc.kontiner.internal"

// Endpoint is one instance's published backend address.
type Endpoint struct {
	Instance   string
	WorkerIP   string
	Port       int
	Generation uint64
	Ready      bool
}

// Service is a stable private name fronting a workload's ready endpoints.
type Service struct {
	Name string
	Port int // the service (front) port
}

// FQDN returns the Service's private fully-qualified name, e.g.
// "notes.svc.kontiner.internal".
func (s Service) FQDN() string {
	return s.Name + "." + Domain
}

// Backends returns the sorted "host:port" addresses that may receive traffic:
// endpoints that are ready and belong to currentGen. Older generations and
// not-ready instances are excluded.
func Backends(eps []Endpoint, currentGen uint64) []string {
	var out []string
	for _, e := range eps {
		if e.Ready && e.Generation == currentGen {
			out = append(out, net.JoinHostPort(e.WorkerIP, strconv.Itoa(e.Port)))
		}
	}
	sort.Strings(out)
	return out
}

// HasBackends reports whether any backend is serving. When false, the ingress
// returns HTTP 503 for the Service.
func HasBackends(eps []Endpoint, currentGen uint64) bool {
	return len(Backends(eps, currentGen)) > 0
}
