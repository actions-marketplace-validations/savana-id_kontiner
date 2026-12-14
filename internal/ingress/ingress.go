// Package ingress models the NGINX ingress: HTTP(S) routing rules that map a
// public host and path to a Service, the TLS material (from Vault), and the
// safe-update flow. A candidate config is validated before it goes live, and
// the previously active config is kept if validation fails, so a bad update
// never takes the ingress down.
package ingress

import (
	"errors"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ErrConflict means two rules claim the same host and path.
var ErrConflict = errors.New("ingress: hostname/path conflict")

// ErrInvalid means a rule or backend field is malformed. Fields are validated
// before rendering because they are interpolated directly into the NGINX config
// and into certificate file paths.
var ErrInvalid = errors.New("ingress: invalid rule")

var (
	hostRE   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62})?(\.[a-z0-9]([a-z0-9-]{0,62})?)*$`)
	pathRE   = regexp.MustCompile(`^/[A-Za-z0-9._~/-]*$`)
	svcRE    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	tlsRefRE = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
)

// Rule maps a public host+path to a Service, with TLS from a Vault reference.
type Rule struct {
	Host    string // e.g. notes.lab.example
	Path    string // e.g. "/"
	Service string // target Service name
	TLSRef  string // Vault path for the TLS cert/key, e.g. kv/ingress/notes
}

// Validate normalizes and checks rules, returning an error if any field is
// malformed, a host has two different TLS references, or two rules claim the
// same host and path. It is used at apply time; RenderConfig runs the same
// checks so no unvalidated value is ever written into a config.
func Validate(rules []Rule) error {
	_, err := normalize(rules)
	return err
}

// normalize lower-cases and trims hostnames, validates every field's format,
// enforces one TLS reference per host, and rejects duplicate host+path. It
// returns the normalized rules.
func normalize(rules []Rule) ([]Rule, error) {
	out := make([]Rule, 0, len(rules))
	seen := map[string]bool{}
	tlsByHost := map[string]string{}
	for _, r := range rules {
		host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(r.Host), "."))
		if !hostRE.MatchString(host) {
			return nil, fmt.Errorf("%w: bad host %q", ErrInvalid, r.Host)
		}
		if !pathRE.MatchString(r.Path) {
			return nil, fmt.Errorf("%w: bad path %q", ErrInvalid, r.Path)
		}
		if !svcRE.MatchString(r.Service) {
			return nil, fmt.Errorf("%w: bad service name %q", ErrInvalid, r.Service)
		}
		if !tlsRefRE.MatchString(r.TLSRef) {
			return nil, fmt.Errorf("%w: bad TLS ref %q", ErrInvalid, r.TLSRef)
		}
		if prev, ok := tlsByHost[host]; ok && prev != r.TLSRef {
			return nil, fmt.Errorf("%w: host %q has conflicting TLS refs", ErrInvalid, host)
		}
		tlsByHost[host] = r.TLSRef
		key := host + "\x00" + r.Path
		if seen[key] {
			return nil, fmt.Errorf("%w: %s%s", ErrConflict, host, r.Path)
		}
		seen[key] = true
		nr := r
		nr.Host = host
		out = append(out, nr)
	}
	return out, nil
}

// validateBackend rejects a backend address that is not a clean host:port, so a
// malformed or injected value never reaches the rendered config.
func validateBackend(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%w: backend %q", ErrInvalid, addr)
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("%w: backend port %q", ErrInvalid, addr)
	}
	if net.ParseIP(host) == nil && !hostRE.MatchString(strings.ToLower(host)) {
		return fmt.Errorf("%w: backend host %q", ErrInvalid, addr)
	}
	return nil
}

// CertPath and KeyPath give the deterministic tmpfs paths where the agent
// renders a host's TLS material fetched from Vault.
func CertPath(host string) string { return "/run/kontiner/ingress/" + host + "/tls.crt" }
func KeyPath(host string) string  { return "/run/kontiner/ingress/" + host + "/tls.key" }

// RenderConfig produces an NGINX config from rules and the current backends per
// Service (Service name -> sorted "host:port" list). A Service with no backends
// renders a location that returns 503 rather than a broken upstream.
func RenderConfig(rules []Rule, backends map[string][]string) (string, error) {
	rules, err := normalize(rules)
	if err != nil {
		return "", err
	}
	for svc, addrs := range backends {
		for _, a := range addrs {
			if err := validateBackend(a); err != nil {
				return "", fmt.Errorf("service %q: %w", svc, err)
			}
		}
	}

	var b strings.Builder

	// Upstreams: one per Service referenced by a rule, deterministic order.
	services := map[string]bool{}
	for _, r := range rules {
		services[r.Service] = true
	}
	svcNames := make([]string, 0, len(services))
	for s := range services {
		svcNames = append(svcNames, s)
	}
	sort.Strings(svcNames)
	for _, s := range svcNames {
		addrs := backends[s]
		if len(addrs) == 0 {
			continue // no upstream block; its locations return 503
		}
		fmt.Fprintf(&b, "upstream %s {\n", upstreamName(s))
		for _, a := range addrs {
			fmt.Fprintf(&b, "    server %s;\n", a)
		}
		b.WriteString("}\n")
	}

	// Servers: group rules by host for one server block each.
	byHost := map[string][]Rule{}
	for _, r := range rules {
		byHost[r.Host] = append(byHost[r.Host], r)
	}
	hosts := make([]string, 0, len(byHost))
	for h := range byHost {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	for _, h := range hosts {
		fmt.Fprintf(&b, "server {\n    listen 443 ssl;\n    server_name %s;\n", h)
		fmt.Fprintf(&b, "    ssl_certificate %s;\n    ssl_certificate_key %s;\n", CertPath(h), KeyPath(h))
		hostRules := byHost[h]
		sort.Slice(hostRules, func(i, j int) bool { return hostRules[i].Path < hostRules[j].Path })
		for _, r := range hostRules {
			fmt.Fprintf(&b, "    location %s {\n", r.Path)
			if len(backends[r.Service]) == 0 {
				b.WriteString("        return 503;\n")
			} else {
				fmt.Fprintf(&b, "        proxy_pass http://%s;\n", upstreamName(r.Service))
			}
			b.WriteString("    }\n")
		}
		b.WriteString("}\n")
	}
	return b.String(), nil
}

func upstreamName(service string) string {
	return "svc_" + strings.ReplaceAll(service, "-", "_")
}
