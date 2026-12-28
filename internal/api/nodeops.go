package api

import (
	"errors"
	"log"
	"net/http"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/master"
)

// UnfenceRequest is the evidence that a fenced node's instances were stopped
// and its volumes unmounted. It must cover everything recorded at fencing
// (GET /api/v1/nodes/{name}: fenceInfo); All asserts exactly that list.
type UnfenceRequest struct {
	// Method is how it was established: stop (the agent or an operator
	// stopped them), power (the host was powered off), or storage (the
	// storage was detached from the host).
	Method    string   `json:"method"`
	Instances []string `json:"instances,omitempty"`
	Volumes   []string `json:"volumes,omitempty"`
	All       bool     `json:"all,omitempty"`
}

// ReleaseRequest lifts the restore hold.
type ReleaseRequest struct {
	// Force lifts it despite waiting nodes or conflicts: the operator has
	// checked them.
	Force bool `json:"force,omitempty"`
}

func (s *Server) nodeOpRoutes(mux *router) {
	mux.HandleFunc("POST /api/v1/nodes/{name}/drain", s.requireID(s.drainNode, ca.RoleOperator))
	mux.HandleFunc("GET /api/v1/nodes/{name}/drain", s.require(s.drainStatus, ca.RoleOperator))
	mux.HandleFunc("GET /api/v1/nodes/{name}/drain/preview", s.require(s.previewDrain, ca.RoleOperator))
	mux.HandleFunc("POST /api/v1/nodes/{name}/drain/versions/{version}", s.requireID(s.drainNodeAt, ca.RoleOperator))
	mux.HandleFunc("POST /api/v1/nodes/{name}/fence", s.requireID(s.fenceNode, ca.RoleOperator))
	mux.HandleFunc("POST /api/v1/nodes/{name}/unfence", s.requireID(s.unfenceNode, ca.RoleOperator))
	mux.HandleFunc("GET /api/v1/restore-hold", s.require(s.restoreHold, ca.RoleOperator))
	mux.HandleFunc("POST /api/v1/restore-hold/release", s.requireID(s.releaseHold, ca.RoleOperator))
}

func (s *Server) drainNode(w http.ResponseWriter, r *http.Request, id Identity) {
	st, err := s.M.DrainNode(r.PathValue("name"), id.Name)
	if err != nil {
		fromError(w, err)
		return
	}
	s.audit(id, "drain node "+st.Node)
	writeJSON(w, http.StatusOK, st)
}

// previewDrain serves GET /api/v1/nodes/{name}/drain/preview: what a drain
// would do now. It changes nothing.
func (s *Server) previewDrain(w http.ResponseWriter, r *http.Request) {
	p, err := s.M.PreviewDrain(r.PathValue("name"), s.now())
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// drainNodeAt serves POST /api/v1/nodes/{name}/drain/versions/{version}:
// drainNode, but 412 unless it would still do what the preview with that
// version showed. It has its own route because an older master would ignore a
// condition on the other one.
func (s *Server) drainNodeAt(w http.ResponseWriter, r *http.Request, id Identity) {
	st, err := s.M.DrainNodeAt(r.PathValue("name"), r.PathValue("version"), id.Name, s.now())
	switch {
	case errors.Is(err, master.ErrStaleDrain):
		writeErr(w, http.StatusPreconditionFailed, CodeConflict, err.Error()+": preview it again")
	case errors.Is(err, master.ErrDrainBusy):
		writeErr(w, http.StatusConflict, CodeConflict, err.Error()+"; wait for them")
	case err != nil:
		fromError(w, err)
	default:
		s.audit(id, "drain node "+st.Node+" as previewed")
		writeJSON(w, http.StatusOK, st)
	}
}

func (s *Server) drainStatus(w http.ResponseWriter, r *http.Request) {
	st, err := s.M.DrainStatus(r.PathValue("name"))
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) fenceNode(w http.ResponseWriter, r *http.Request, id Identity) {
	n, err := s.M.FenceNode(r.PathValue("name"), s.now(), id.Name)
	if err != nil {
		fromError(w, err)
		return
	}
	s.audit(id, "fence node "+n.Name)
	writeJSON(w, http.StatusOK, n)
}

func (s *Server) unfenceNode(w http.ResponseWriter, r *http.Request, id Identity) {
	var req UnfenceRequest
	if !decode(w, r, &req) {
		return
	}
	name := r.PathValue("name")
	ev := cluster.StopEvidence{Method: req.Method, StoppedInstances: req.Instances, UnmountedVolumes: req.Volumes}
	if req.All {
		n, err := s.M.Nodes.Get(name)
		if err != nil {
			fromError(w, err)
			return
		}
		if n.FenceInfo != nil {
			ev.StoppedInstances, ev.UnmountedVolumes = n.FenceInfo.Instances, n.FenceInfo.Volumes
		}
	}
	n, err := s.M.UnfenceNode(name, ev, id.Name)
	if errors.Is(err, cluster.ErrInsufficientEvidence) {
		writeErr(w, http.StatusConflict, CodeConflict, "the evidence must name a method (stop, power, storage) and cover every instance and volume recorded at fencing")
		return
	}
	if err != nil {
		fromError(w, err)
		return
	}
	s.audit(id, "unfence node "+n.Name+" ("+req.Method+")")
	writeJSON(w, http.StatusOK, n)
}

func (s *Server) restoreHold(w http.ResponseWriter, _ *http.Request) {
	st, err := s.M.RestoreHoldStatus()
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) releaseHold(w http.ResponseWriter, r *http.Request, id Identity) {
	var req ReleaseRequest
	if !decode(w, r, &req) {
		return
	}
	st, err := s.M.ReleaseRestoreHold(req.Force)
	if errors.Is(err, master.ErrHoldNotClear) {
		writeErr(w, http.StatusConflict, CodeConflict, err.Error())
		return
	}
	if err != nil {
		fromError(w, err)
		return
	}
	if st.Active {
		msg := "release restore hold"
		if req.Force {
			msg += " (force)"
		}
		s.audit(id, msg)
	}
	writeJSON(w, http.StatusOK, st)
}

// audit records an operator mutation in the master's log (the journal under
// systemd), with the caller's identity.
func (s *Server) audit(id Identity, action string) {
	log.Printf("audit: %s by %s (%s)", action, id.Name, id.Role)
}
