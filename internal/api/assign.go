package api

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/savana-id/kontiner/internal/master"
)

// AssignmentList is what a worker runs. FenceEpoch is the node's current
// fencing token; the agent must hold it before acting. ControlPlaneEpoch
// changes when the control-plane state is restored from a backup: the agent
// echoes it in its reports, and a report under another epoch is refused
// until the agent has fetched this list again (CodeStaleEpoch).
type AssignmentList struct {
	FenceEpoch        uint64              `json:"fenceEpoch"`
	ControlPlaneEpoch int64               `json:"controlPlaneEpoch"`
	Items             []master.Assignment `json:"items"`
}

// InstanceReport carries a worker's instance statuses.
type InstanceReport struct {
	FenceEpoch        uint64                  `json:"fenceEpoch"`
	ControlPlaneEpoch int64                   `json:"controlPlaneEpoch"`
	Instances         []master.InstanceStatus `json:"instances"`
}

// InstanceReportResult lists the instances the master rejected: the agent
// must stop them.
type InstanceReportResult struct {
	Accepted int               `json:"accepted"`
	Rejected []master.Rejected `json:"rejected,omitempty"`
}

// ownUnfencedNode checks that a worker acts on its own, unfenced node.
func (s *Server) ownUnfencedNode(w http.ResponseWriter, r *http.Request, id Identity) (uint64, bool) {
	name := r.PathValue("name")
	if name != id.Name {
		writeErr(w, http.StatusForbidden, CodeForbidden, "a worker may only act on its own node")
		return 0, false
	}
	n, err := s.M.Nodes.Get(name)
	if err != nil {
		fromError(w, err)
		return 0, false
	}
	if n.Fenced {
		writeErr(w, http.StatusForbidden, CodeForbidden, "node is fenced: stop instances and provide stop evidence before reporting")
		return 0, false
	}
	return n.FenceEpoch, true
}

func (s *Server) nodeAssignments(w http.ResponseWriter, r *http.Request, id Identity) {
	epoch, ok := s.ownUnfencedNode(w, r, id)
	if !ok {
		return
	}
	items, err := s.M.NodeAssignments(id.Name)
	if err != nil {
		fromError(w, err)
		return
	}
	if items == nil {
		items = []master.Assignment{}
	}
	writeJSON(w, http.StatusOK, AssignmentList{FenceEpoch: epoch, ControlPlaneEpoch: s.controlPlaneEpoch(), Items: items})
}

func (s *Server) reportInstances(w http.ResponseWriter, r *http.Request, id Identity) {
	if _, ok := s.ownUnfencedNode(w, r, id); !ok {
		return
	}
	var rep InstanceReport
	if !decode(w, r, &rep) {
		return
	}
	if !s.currentEpoch(w, rep.ControlPlaneEpoch) {
		return
	}
	rejected, err := s.M.ReportInstances(id.Name, rep.FenceEpoch, rep.Instances, s.now())
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, InstanceReportResult{Accepted: len(rep.Instances) - len(rejected), Rejected: rejected})
}

func (s *Server) ingressConfig(w http.ResponseWriter, _ *http.Request) {
	c, err := s.M.IngressConfig()
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// IngressAck reports the configuration generation the ingress controller
// has applied (validated and reloaded).
type IngressAck struct {
	Generation uint64 `json:"generation"`
}

func (s *Server) ingressAck(w http.ResponseWriter, r *http.Request) {
	var req IngressAck
	if !decode(w, r, &req) {
		return
	}
	acked, err := s.M.AckIngress(req.Generation)
	if errors.Is(err, master.ErrFutureGeneration) {
		writeErr(w, http.StatusConflict, CodeConflict, err.Error())
		return
	}
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, IngressAck{Generation: acked})
}

// controlPlaneEpoch is the store's restore epoch (0 for a store without one).
func (s *Server) controlPlaneEpoch() int64 {
	if e, ok := s.M.KV.(interface{ Epoch() int64 }); ok {
		return e.Epoch()
	}
	return 0
}

// currentEpoch refuses a worker report made under another control-plane
// epoch: the worker acted on state from before a restore and must fetch its
// assignments again before its reports count.
func (s *Server) currentEpoch(w http.ResponseWriter, got int64) bool {
	if cur := s.controlPlaneEpoch(); got != cur {
		writeErr(w, http.StatusConflict, CodeStaleEpoch, fmt.Sprintf("control-plane epoch %d is stale (now %d: the state was restored from a backup); fetch assignments again", got, cur))
		return false
	}
	return true
}
