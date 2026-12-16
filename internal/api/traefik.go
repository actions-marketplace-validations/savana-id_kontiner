package api

import (
	"log"
	"net/http"
	"strings"
	"sync"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/traefik"
)

// traefikConfig serves the route table as Traefik dynamic configuration,
// for the HTTP provider of the Traefik that kt setup traefik installs. It
// carries the TLS keys of every routed host: only the ingress identity and
// operators may read it.
func (s *Server) traefikConfig(w http.ResponseWriter, _ *http.Request) {
	c, err := s.M.IngressConfig()
	if err != nil {
		fromError(w, err)
		return
	}
	certs, notes := s.M.IngressTLS(c.Routes)
	s.logTLSNotes(notes)
	body, err := traefik.Dynamic(c, certs)
	if err != nil {
		fromError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(body)
}

var tlsNotes struct {
	sync.Mutex
	last string
}

// logTLSNotes logs why hosts lack their certificate, once per change
// (Traefik polls every few seconds).
func (s *Server) logTLSNotes(notes []string) {
	joined := strings.Join(notes, "; ")
	tlsNotes.Lock()
	defer tlsNotes.Unlock()
	if joined == tlsNotes.last {
		return
	}
	tlsNotes.last = joined
	if joined != "" {
		log.Printf("ingress: served with Traefik's default certificate: %s", joined)
	}
}

// ingressCredentials issues a fresh ingress identity (operator only).
func (s *Server) ingressCredentials(w http.ResponseWriter, _ *http.Request) {
	cert, key, err := s.M.CA.IssueClientFor("traefik", ca.RoleIngress, ca.MaxClientValidity)
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, MonitoringCredentials{CA: string(s.M.CA.CertPEM()), Certificate: string(cert), Key: string(key)})
}
