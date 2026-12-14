// Package dns builds the private DNS zone that points Service names at the
// cluster's private ingress address, so clients reach Services through the
// ingress proxy by name.
package dns

import "sort"

// Record is one private DNS entry: a name and the address it resolves to.
type Record struct {
	Name   string
	Target string
}

// Zone is a private DNS zone (name -> target).
type Zone struct {
	records map[string]string
}

// NewZone returns an empty zone.
func NewZone() *Zone {
	return &Zone{records: map[string]string{}}
}

// Set points name at target, replacing any existing entry.
func (z *Zone) Set(name, target string) {
	z.records[name] = target
}

// Resolve returns the target for name, if any.
func (z *Zone) Resolve(name string) (string, bool) {
	t, ok := z.records[name]
	return t, ok
}

// Records returns all entries sorted by name.
func (z *Zone) Records() []Record {
	names := make([]string, 0, len(z.records))
	for n := range z.records {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]Record, 0, len(names))
	for _, n := range names {
		out = append(out, Record{Name: n, Target: z.records[n]})
	}
	return out
}
