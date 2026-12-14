package api

import (
	"errors"
	"fmt"
	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/store"
	"net/http"
	"strings"

	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/operation"
)

// ApplyResponse is a deploy.Result plus whether a new revision was recorded.
type ApplyResponse struct {
	deploy.Result
	Changed bool `json:"changed"`
}

// InvalidManifest lists every problem in a rejected manifest.
type InvalidManifest struct {
	Error struct {
		Code     string   `json:"code"`
		Message  string   `json:"message"`
		Problems []string `json:"problems"`
	} `json:"error"`
}

// result builds the CI-facing view. Until the Box controller reports
// per-member progress, every member carries the operation's phase.
func result(op operation.Operation, rec master.BoxRecord) deploy.Result {
	r := deploy.Result{OperationID: op.ID, Box: rec.Name, Revision: rec.Revision, Phase: string(op.Phase), Reason: op.Reason}
	for _, m := range rec.Bundle.Members {
		r.Members = append(r.Members, deploy.Member{Kind: m.Kind, Name: m.Name, Phase: string(op.Phase)})
	}
	return r
}

func (s *Server) apply(w http.ResponseWriter, r *http.Request, id Identity) {
	r.Body = http.MaxBytesReader(w, r.Body, manifest.MaxBytes)
	b, err := manifest.Parse(r.Body)
	if err != nil {
		var inv *manifest.Error
		if errors.As(err, &inv) {
			var body InvalidManifest
			body.Error.Code, body.Error.Message, body.Error.Problems = CodeInvalid, "invalid manifest", inv.Problems
			writeJSON(w, http.StatusBadRequest, body)
			return
		}
		writeErr(w, http.StatusBadRequest, CodeInvalid, "read manifest: "+err.Error())
		return
	}
	if !id.MayUseBox(b.Box) {
		forbiddenBox(w, id, b.Box)
		return
	}
	if r.URL.Query().Get("dryRun") == "true" {
		writeJSON(w, http.StatusOK, map[string]any{"box": b.Box, "members": b.Members, "valid": true})
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if len(key) > 128 {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "Idempotency-Key is longer than 128 characters")
		return
	}
	res, err := s.M.ApplyBox(b, key, id.Caller())
	switch {
	case errors.Is(err, operation.ErrTargetBusy):
		writeErr(w, http.StatusConflict, CodeConflict, "another operation is in progress for box "+b.Box+"; wait for it or abort it")
		return
	case errors.Is(err, operation.ErrIdempotencyMismatch):
		writeErr(w, http.StatusConflict, CodeConflict, err.Error())
		return
	case err != nil:
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, ApplyResponse{Result: result(res.Operation, res.Box), Changed: res.Changed})
}

// forbiddenBox rejects a deployer whose certificate is scoped to other Boxes.
func forbiddenBox(w http.ResponseWriter, id Identity, box string) {
	if master.SystemBox(box) {
		writeErr(w, http.StatusForbidden, CodeForbidden, fmt.Sprintf("Box %s is a system Box: only operators may read or change it", box))
		return
	}
	writeErr(w, http.StatusForbidden, CodeForbidden,
		fmt.Sprintf("identity %s may only use Box(es) %s, not %s", id.Name, strings.Join(id.Boxes, ", "), box))
}

// BoxList is the answer of GET /api/v1/boxes.
type BoxList struct {
	Items []master.BoxSummary `json:"items"`
}

// listBoxes lists the Boxes the caller may use: all for an operator, the
// allowed ones for a deployer limited to some Boxes.
func (s *Server) listBoxes(w http.ResponseWriter, _ *http.Request, id Identity) {
	all, err := s.M.ListBoxes()
	if err != nil {
		fromError(w, err)
		return
	}
	items := make([]master.BoxSummary, 0, len(all))
	for _, b := range all {
		if id.MayUseBox(b.Name) {
			items = append(items, b)
		}
	}
	writeJSON(w, http.StatusOK, BoxList{Items: items})
}

// deleteBox serves DELETE /api/v1/boxes/{name} (operators only): it starts
// the delete operation and answers 202 with it.
func (s *Server) deleteBox(w http.ResponseWriter, r *http.Request, id Identity) {
	name := r.PathValue("name")
	op, err := s.M.DeleteBox(name, r.Header.Get("Idempotency-Key"), id.Caller())
	switch {
	case errors.Is(err, operation.ErrTargetBusy):
		writeErr(w, http.StatusConflict, CodeConflict, "another operation is in progress for this box; wait for it or abort it")
		return
	case errors.Is(err, operation.ErrIdempotencyMismatch):
		writeErr(w, http.StatusConflict, CodeConflict, err.Error())
		return
	case err != nil:
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, ApplyResponse{Result: result(op, master.BoxRecord{Name: name}), Changed: true})
}

func (s *Server) getBox(w http.ResponseWriter, r *http.Request, id Identity) {
	if !id.MayUseBox(r.PathValue("name")) {
		forbiddenBox(w, id, r.PathValue("name"))
		return
	}
	st, err := s.M.GetBoxStatus(r.PathValue("name"))
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// RollbackRequest names the revision to return to (0: the last successful).
type RollbackRequest struct {
	ToRevision int64 `json:"toRevision"`
}

func (s *Server) rollback(w http.ResponseWriter, r *http.Request, id Identity) {
	if !id.MayUseBox(r.PathValue("name")) {
		forbiddenBox(w, id, r.PathValue("name"))
		return
	}
	var req RollbackRequest
	if !decode(w, r, &req) {
		return
	}
	res, err := s.M.RollbackBox(r.PathValue("name"), req.ToRevision, r.Header.Get("Idempotency-Key"), id.Caller())
	switch {
	case errors.Is(err, master.ErrNoRollbackTarget):
		writeErr(w, http.StatusConflict, CodeConflict, err.Error())
		return
	case errors.Is(err, operation.ErrTargetBusy):
		writeErr(w, http.StatusConflict, CodeConflict, "another operation is in progress for this box; wait for it or abort it")
		return
	case err != nil:
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, ApplyResponse{Result: result(res.Operation, res.Box), Changed: res.Changed})
}

// boxOperation returns the CI view of an apply operation, for `operation wait`.
func (s *Server) operationResult(w http.ResponseWriter, r *http.Request, id Identity) {
	op, ok := s.visibleOperation(w, r, id)
	if !ok {
		return
	}
	var rec master.BoxRecord
	if op.Type == master.OpDeleteBox {
		rec = master.BoxRecord{Name: strings.TrimPrefix(op.Target, "box/")}
	}
	if op.Type == master.OpApplyBox {
		// The revision this operation rolls out, not whatever is latest.
		var err error
		rec, err = s.M.BoundRevision(op)
		if errors.Is(err, master.ErrUnbound) {
			rec = master.BoxRecord{Name: strings.TrimPrefix(op.Target, "box/")}
		} else if err != nil {
			fromError(w, err)
			return
		}
	}
	res := result(op, rec)
	if members, err := s.M.RolloutMembers(op.ID); err == nil {
		res.Members = members
	}
	writeJSON(w, http.StatusOK, res)
}

// AbortRequest gives the reason recorded on the operation.
type AbortRequest struct {
	Reason string `json:"reason"`
}

func (s *Server) abort(w http.ResponseWriter, r *http.Request, id Identity) {
	var req AbortRequest
	if !decode(w, r, &req) {
		return
	}
	target, ok := s.visibleOperation(w, r, id)
	if !ok {
		return
	}
	if id.Role == ca.RoleDeployer && target.Caller != id.Caller() {
		writeErr(w, http.StatusForbidden, CodeForbidden, "a deployer may only abort its own applies")
		return
	}
	reason := "aborted by " + id.Name
	if req.Reason != "" {
		reason += ": " + req.Reason
	}
	op, err := s.M.AbortOperation(target.ID, reason)
	if errors.Is(err, master.ErrNotAbortable) || errors.Is(err, master.ErrDeleteNotAbortable) {
		writeErr(w, http.StatusConflict, CodeConflict, err.Error())
		return
	}
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, viewOf(op))
}

// visibleOperation loads the operation in the path if id may see it:
// operators see all, deployers only Box applies.
func (s *Server) visibleOperation(w http.ResponseWriter, r *http.Request, id Identity) (operation.Operation, bool) {
	op, err := s.M.Operations.Get(r.PathValue("id"))
	if err == nil && id.Role == ca.RoleDeployer &&
		(op.Type != master.OpApplyBox || !id.MayUseBox(strings.TrimPrefix(op.Target, "box/"))) {
		err = store.ErrNotFound // do not reveal other operations
	}
	if err != nil {
		fromError(w, err)
		return operation.Operation{}, false
	}
	return op, true
}
