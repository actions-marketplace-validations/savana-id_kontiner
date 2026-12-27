package api

import (
	"crypto/tls"
	"fmt"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
)

// The public listener serves operators and CI from outside the private
// network, at the master's public IP (no DNS). It differs from the private
// listener in four ways:
//
//   - mutual TLS 1.3 from the handshake: a connection without a client
//     certificate from the cluster CA never reaches HTTP;
//   - only operator and deployer identities, and only certificates that
//     live at most PublicMaxCertLifetime (short-lived, per operator);
//   - only the routes in publicRoutes: list nodes, apply and read Boxes,
//     read and wait for operations. Enrollment, certificates and tokens,
//     worker routes, metrics, secrets and every other route answer 403;
//   - every mutation and every refusal is logged (caller, source, method,
//     path, status; never headers, bodies, or credentials).

// DefaultPublicMaxCertLifetime bounds the lifetime of a client certificate
// the public listener accepts.
const DefaultPublicMaxCertLifetime = 30 * 24 * time.Hour

// publicRoutes are the method+pattern pairs the public listener serves.
var publicRoutes = []string{
	"GET /api/v1/nodes",
	"POST /api/v1/apply",
	"GET /api/v1/boxes",
	"GET /api/v1/boxes/{name}",
	"GET /api/v1/operations",
	"GET /api/v1/operations/{id}",
	"GET /api/v1/operations/{id}/result",
}

// PublicTLSConfig is TLSConfig for the public listener: a client
// certificate from the cluster CA is required in the handshake.
func PublicTLSConfig(authority *ca.CA, serverCertPEM, serverKeyPEM []byte) (*tls.Config, error) {
	cfg, err := TLSConfig(authority, serverCertPEM, serverKeyPEM)
	if err != nil {
		return nil, err
	}
	return requireClientCert(cfg), nil
}

func requireClientCert(cfg *tls.Config) *tls.Config {
	cfg.ClientAuth = tls.RequireAndVerifyClientCert
	return cfg
}

// PublicHandler wraps the API handler (from Handler) for the public
// listener. maxLifetime 0 means DefaultPublicMaxCertLifetime.
func (s *Server) PublicHandler(api http.Handler, maxLifetime time.Duration) http.Handler {
	if maxLifetime <= 0 {
		maxLifetime = DefaultPublicMaxCertLifetime
	}
	mux := http.NewServeMux()
	for _, p := range publicRoutes {
		mux.Handle(p, api)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, http.StatusForbidden, CodeForbidden, "not available on the public listener: use the private network")
	})
	gate := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := identity(r)
		if !ok {
			writeErr(w, http.StatusUnauthorized, CodeUnauthenticated, "a client certificate from the cluster CA with a Kontiner role is required")
			return
		}
		if id.Role != ca.RoleOperator && id.Role != ca.RoleDeployer {
			writeErr(w, http.StatusForbidden, CodeForbidden, fmt.Sprintf("role %s may not use the public listener", id.Role))
			return
		}
		if life := id.Cert.NotAfter.Sub(id.Cert.NotBefore); life > maxLifetime {
			writeErr(w, http.StatusForbidden, CodeForbidden, fmt.Sprintf("the public listener accepts client certificates valid for at most %s; this one is valid for %s: issue a shorter-lived one (kt master user rotate --valid-for)", maxLifetime, life.Round(time.Hour)))
			return
		}
		mux.ServeHTTP(w, r)
	})
	return s.publicAudit(gate)
}

// publicAudit logs mutations and refusals on the public listener.
func (s *Server) publicAudit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		if r.Method == http.MethodGet && rec.status < 400 {
			return
		}
		who := "unauthenticated"
		if id, ok := identity(r); ok {
			who = fmt.Sprintf("%s (%s, serial %s)", id.Name, id.Role, id.Cert.SerialNumber.Text(16))
		}
		src, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			src = r.RemoteAddr
		}
		log.Printf("audit: public %s %s -> %d by %s from %s", r.Method, r.URL.Path, rec.status, who, src)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wrote {
		r.status, r.wrote = code, true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	r.wrote = true
	return r.ResponseWriter.Write(b)
}

// Flush keeps streaming responses working through the recorder.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// notRevoked refuses a revoked identity. An unreadable revocation list
// refuses everyone (503) rather than letting a revoked identity in.
func (s *Server) notRevoked(w http.ResponseWriter, id Identity) bool {
	if s.M == nil || id.Cert == nil {
		return true
	}
	revoked, why, err := s.M.Revoked(id.Cert, s.now())
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, CodeInternal, "cannot check revoked identities; retry")
		return false
	}
	if revoked {
		writeErr(w, http.StatusUnauthorized, CodeUnauthenticated, why)
		return false
	}
	return true
}
