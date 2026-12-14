package api

import (
	"fmt"
	"net/http"

	"github.com/savana-id/kontiner/internal/volume"
)

// MaxVolumeStateNames bounds one volume-state request.
const MaxVolumeStateNames = 1024

// VolumeStateRequest names the volumes a worker holds locally.
type VolumeStateRequest struct {
	ControlPlaneEpoch int64    `json:"controlPlaneEpoch"`
	Names             []string `json:"names"`
}

// VolumeState is what a worker needs to reconcile interrupted moves: the
// ownership record of each named volume that has one (a volume absent
// here was never moved) and the move operations still running.
type VolumeState struct {
	ControlPlaneEpoch int64                       `json:"controlPlaneEpoch"`
	Owners            map[string]volume.Ownership `json:"owners"`
	RunningMoves      []string                    `json:"runningMoves"`
}

// volumeState serves POST /api/v1/nodes/{name}/volume-state. It requires
// the current control-plane epoch: a worker must not delete data on the
// word of state it has not yet resynced with.
func (s *Server) volumeState(w http.ResponseWriter, r *http.Request, id Identity) {
	if _, ok := s.ownUnfencedNode(w, r, id); !ok {
		return
	}
	var req VolumeStateRequest
	if !decode(w, r, &req) {
		return
	}
	if !s.currentEpoch(w, req.ControlPlaneEpoch) {
		return
	}
	if len(req.Names) > MaxVolumeStateNames {
		writeErr(w, http.StatusBadRequest, CodeInvalid, fmt.Sprintf("at most %d volume names", MaxVolumeStateNames))
		return
	}
	for _, n := range req.Names {
		if !volume.ValidName(n) {
			writeErr(w, http.StatusBadRequest, CodeInvalid, fmt.Sprintf("invalid volume name %q", n))
			return
		}
	}
	owners, running, err := s.M.VolumeState(req.Names)
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, VolumeState{ControlPlaneEpoch: s.controlPlaneEpoch(), Owners: owners, RunningMoves: running})
}
