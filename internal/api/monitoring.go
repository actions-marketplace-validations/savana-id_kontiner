package api

import (
	"net/http"

	"github.com/savana-id/kontiner/internal/ca"
)

// MonitoringCredentials is a monitoring identity for the Prometheus that kt
// setup-monitoring installs: it may only read /metrics and the scrape
// targets.
type MonitoringCredentials struct {
	CA          string `json:"ca"`
	Certificate string `json:"certificate"`
	Key         string `json:"key"`
}

// monitoringCredentials issues a fresh monitoring identity (operator only:
// operators may already create every other identity's equivalent).
func (s *Server) monitoringCredentials(w http.ResponseWriter, _ *http.Request) {
	cert, key, err := s.M.CA.IssueClientFor("prometheus", ca.RoleMonitoring, ca.MaxClientValidity)
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, MonitoringCredentials{CA: string(s.M.CA.CertPEM()), Certificate: string(cert), Key: string(key)})
}
