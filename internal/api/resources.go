package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/master"
)

// ItemList is the answer of the resource list endpoints.
type ItemList[T any] struct {
	Items []T `json:"items"`
}

// list serves one resource listing: all items for an operator; for a
// deployer, only those of Boxes it may use (box returns "" for an item that
// belongs to no Box, which a deployer does not see).
func list[T any](load func() ([]T, error), box func(T) string) func(http.ResponseWriter, *http.Request, Identity) {
	return func(w http.ResponseWriter, _ *http.Request, id Identity) {
		all, err := load()
		if err != nil {
			fromError(w, err)
			return
		}
		items := make([]T, 0, len(all))
		for _, it := range all {
			if id.Role != ca.RoleDeployer {
				items = append(items, it)
			} else if b := box(it); b != "" && id.MayUseBox(b) {
				items = append(items, it)
			}
		}
		writeJSON(w, http.StatusOK, ItemList[T]{Items: items})
	}
}

func (s *Server) resourceRoutes(mux *http.ServeMux) {
	roles := []string{ca.RoleOperator, ca.RoleDeployer}
	mux.HandleFunc("GET /api/v1/workloads", s.requireID(list(s.M.ListWorkloads, func(x master.WorkloadSummary) string { return x.Box }), roles...))
	mux.HandleFunc("GET /api/v1/services", s.requireID(list(s.M.ListServices, func(x master.ServiceSummary) string { return x.Box }), roles...))
	mux.HandleFunc("GET /api/v1/ingresses", s.requireID(list(s.M.ListIngresses, func(x master.IngressSummary) string { return x.Box }), roles...))
	mux.HandleFunc("GET /api/v1/volumes", s.requireID(list(s.M.ListVolumes, func(x master.VolumeSummary) string { return x.Box }), roles...))
	mux.HandleFunc("POST /api/v1/volumes", s.requireID(s.createVolume, ca.RoleOperator))
	mux.HandleFunc("GET /api/v1/cronjobs", s.requireID(list(func() ([]master.CronJobSummary, error) { return s.M.ListCronJobs(s.now()) },
		func(x master.CronJobSummary) string { return x.Box }), roles...))
	mux.HandleFunc("GET /api/v1/instances", s.requireID(list(s.M.ListInstances, func(x master.InstanceSummary) string { return x.Box }), roles...))
	// A deployer sees apply operations of its Boxes, as with GET /operations/{id}.
	mux.HandleFunc("GET /api/v1/operations", s.requireID(list(s.M.ListOperations, func(x master.OperationSummary) string {
		if x.Type != master.OpApplyBox {
			return ""
		}
		return strings.TrimPrefix(x.Target, "box/")
	}), roles...))
}

// CreateVolumeRequest is the body of POST /api/v1/volumes.
type CreateVolumeRequest struct {
	Name string `json:"name"`
	Node string `json:"node"`
}

// createVolume records a volume for a worker to create: 201 when new, 200
// when it was already requested on the same node, 409 for another node.
func (s *Server) createVolume(w http.ResponseWriter, r *http.Request, id Identity) {
	var req CreateVolumeRequest
	if !decode(w, r, &req) {
		return
	}
	if req.Name == "" || req.Node == "" {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "name and node are required")
		return
	}
	v, created, err := s.M.CreateVolume(req.Name, req.Node, id.Caller(), s.now())
	switch {
	case errors.Is(err, master.ErrInvalidVolume):
		writeErr(w, http.StatusBadRequest, CodeInvalid, err.Error())
	case errors.Is(err, master.ErrVolumeExists):
		writeErr(w, http.StatusConflict, CodeConflict, err.Error())
	case err != nil:
		fromError(w, err)
	case created:
		writeJSON(w, http.StatusCreated, v)
	default:
		writeJSON(w, http.StatusOK, v)
	}
}
