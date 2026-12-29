package api

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"

	"github.com/savana-id/kontiner/internal/ca"
)

// routineReports are the calls other than GET that agents make all the time
// to report state or answer the master. They change nothing an operator
// decides, so the audit log leaves them out for the role named here.
var routineReports = map[string]string{
	"POST /api/v1/nodes/{name}/status":                       ca.RoleWorker,
	"POST /api/v1/nodes/{name}/instances":                    ca.RoleWorker,
	"POST /api/v1/nodes/{name}/volume-state":                 ca.RoleWorker,
	"POST /api/v1/nodes/{name}/moves":                        ca.RoleWorker,
	"POST /api/v1/nodes/{name}/moves/{op}/{volume}/data":     ca.RoleWorker, // the operator's request is logged
	"POST /api/v1/nodes/{name}/log-replies":                  ca.RoleWorker,
	"POST /api/v1/nodes/{name}/exec-sessions/{id}":           ca.RoleWorker, // the operator's side is logged
	"POST /api/v1/nodes/{name}/instance-material/{instance}": ca.RoleWorker, // logged when it issues an identity
	"POST /api/v1/ingress/ack":                               ca.RoleWorker,
	"PUT /api/v1/kinds/{kind}/objects/{box}/{name}/status":   ca.RoleBox,
}

// auditPrivate selects what the private listener logs: every change, done or
// refused, except routine reports.
func auditPrivate(r *http.Request, _ int) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Pattern == "" {
		return false
	}
	role, routine := routineReports[r.Pattern]
	if !routine {
		return true
	}
	id, ok := identity(r)
	return !ok || id.Role != role
}

type ctxAudited struct{}

// audited logs the requests that selected picks, once they are answered:
// caller, source, method, path, and status; never headers, query, body, or
// credentials. The public handler wraps the private one, and only the outer
// of the two logs.
func audited(listener string, next http.Handler, selected func(r *http.Request, status int) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Context().Value(ctxAudited{}) != nil {
			next.ServeHTTP(w, r)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), ctxAudited{}, true))
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		defer func() { // also when the handler gives up with a panic
			if selected(r, rec.status) {
				// The escaped path keeps a line break in it from forging a line.
				log.Printf("audit: %s %s %s -> %d by %s from %s", listener, r.Method, r.URL.EscapedPath(), rec.status, auditCaller(r), auditSource(r))
			}
		}()
		next.ServeHTTP(rec, r)
	})
}

func auditCaller(r *http.Request) string {
	id, ok := identity(r)
	if !ok {
		return "unauthenticated"
	}
	return fmt.Sprintf("%s (%s, serial %s)", id.Name, id.Role, id.Cert.SerialNumber.Text(16))
}

func auditSource(r *http.Request) string {
	src, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return src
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

// Unwrap lets http.ResponseController reach the connection: exec sessions
// set deadlines on it and use both directions at once.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
