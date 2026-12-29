package api

import (
	"errors"
	"fmt"
	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/store"
	"io"
	"net/http"
	"strconv"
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
	if a := b.APIAccess; a != nil && (id.Role != ca.RoleOperator || !master.PluginBox(b.Box) ||
		a.Scope == manifest.ScopeSecretsWrite && master.SystemBox(a.Boxes[0])) {
		writeErr(w, http.StatusForbidden, CodeForbidden, "only operators can grant API access, only to a plugin Box, and never to a system target")
		return
	}
	if b.Box != master.IngressBox {
		for _, sv := range b.Services {
			if sv.Spec.Type == manifest.ServiceTypeHostPort {
				var body InvalidManifest
				body.Error.Code, body.Error.Message = CodeInvalid, "invalid manifest"
				body.Error.Problems = []string{fmt.Sprintf("Service %q: type HostPort is reserved for the ingress Box %q (kt setup traefik)", sv.Name, master.IngressBox)}
				writeJSON(w, http.StatusBadRequest, body)
				return
			}
		}
	}
	if err := s.M.CheckObjects(b); err != nil {
		invalidManifest(w, err)
		return
	}
	if r.URL.Query().Get("dryRun") == "true" {
		reply := map[string]any{"box": b.Box, "members": b.Members, "valid": true}
		if r.URL.Query().Get("preview") == "true" {
			p, err := s.M.PreviewApply(b)
			if err != nil {
				invalidManifest(w, err)
				return
			}
			reply["preview"] = p
		}
		writeJSON(w, http.StatusOK, reply)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if len(key) > 128 {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "Idempotency-Key is longer than 128 characters")
		return
	}
	// If-Match: REVISION applies only to that revision of the Box, and
	// If-None-Match: * only when there is no such Box yet.
	var res master.ApplyResult
	match, none := strings.Trim(r.Header.Get("If-Match"), `" `), r.Header.Get("If-None-Match")
	n, perr := strconv.ParseInt(match, 10, 64)
	switch {
	case match == "" && none == "":
		res, err = s.M.ApplyBox(b, key, id.Caller())
	case match == "" && none == "*":
		res, err = s.M.ApplyBoxAt(b, 0, key, id.Caller())
	case none == "" && perr == nil && n > 0:
		res, err = s.M.ApplyBoxAt(b, n, key, id.Caller())
	default:
		writeErr(w, http.StatusBadRequest, CodeInvalid, "give either If-Match with a Box revision number, or If-None-Match: *")
		return
	}
	switch {
	case errors.Is(err, manifest.ErrInvalid):
		invalidManifest(w, err)
		return
	case errors.Is(err, master.ErrStaleRevision):
		writeErr(w, http.StatusPreconditionFailed, CodeConflict, err.Error())
		return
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

// invalidManifest answers a *manifest.Error (or another error) as 400.
func invalidManifest(w http.ResponseWriter, err error) {
	var inv *manifest.Error
	if !errors.As(err, &inv) {
		fromError(w, err)
		return
	}
	var body InvalidManifest
	body.Error.Code, body.Error.Message, body.Error.Problems = CodeInvalid, "invalid manifest", inv.Problems
	writeJSON(w, http.StatusBadRequest, body)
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
	op, err := s.M.DeleteBox(r.PathValue("name"), r.Header.Get("Idempotency-Key"), id.Caller())
	writeDelete(w, r, op, err)
}

// DeleteBoxRequest names the only revision of the Box that may be deleted.
type DeleteBoxRequest struct {
	IfRevision int64 `json:"ifRevision"`
}

// deleteBoxAt serves POST /api/v1/boxes/{name}/delete (operators only):
// deleteBox, but 412 unless the Box is still at a revision. It has its own
// route because an older master would ignore a condition on the other one.
func (s *Server) deleteBoxAt(w http.ResponseWriter, r *http.Request, id Identity) {
	var req DeleteBoxRequest
	if !decode(w, r, &req) {
		return
	}
	if req.IfRevision < 1 {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "ifRevision must be a Box revision number")
		return
	}
	op, err := s.M.DeleteBoxAt(r.PathValue("name"), req.IfRevision, r.Header.Get("Idempotency-Key"), id.Caller())
	writeDelete(w, r, op, err)
}

func writeDelete(w http.ResponseWriter, r *http.Request, op operation.Operation, err error) {
	switch {
	case errors.Is(err, master.ErrStaleRevision):
		writeErr(w, http.StatusPreconditionFailed, CodeConflict, err.Error())
	case errors.Is(err, operation.ErrTargetBusy):
		writeErr(w, http.StatusConflict, CodeConflict, "another operation is in progress for this box; wait for it or abort it")
	case errors.Is(err, operation.ErrIdempotencyMismatch):
		writeErr(w, http.StatusConflict, CodeConflict, err.Error())
	case err != nil:
		fromError(w, err)
	default:
		writeJSON(w, http.StatusAccepted, ApplyResponse{Result: result(op, master.BoxRecord{Name: r.PathValue("name")}), Changed: true})
	}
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
	// IfRevision, when not 0, refuses the rollback (412) unless it is the
	// Box's desired revision. It is in the body and not in If-Match because a
	// master that does not know it refuses the field, and would ignore the header.
	IfRevision int64 `json:"ifRevision,omitempty"`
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
	if req.IfRevision < 0 {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "ifRevision must be a Box revision number")
		return
	}
	res, err := s.M.RollbackBox(r.PathValue("name"), req.ToRevision, req.IfRevision, r.Header.Get("Idempotency-Key"), id.Caller())
	switch {
	case errors.Is(err, manifest.ErrInvalid):
		invalidManifest(w, err) // e.g. a Config it uses is gone
		return
	case errors.Is(err, master.ErrStaleRevision):
		writeErr(w, http.StatusPreconditionFailed, CodeConflict, err.Error())
		return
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
	if op.Type == master.OpDeleteBox || op.Type == master.OpMigrate {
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
	if errors.Is(err, master.ErrNotAbortable) || errors.Is(err, master.ErrDeleteNotAbortable) || errors.Is(err, master.ErrMigrationCommitted) {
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

// patchWorkload serves PATCH /api/v1/boxes/{name}/workloads/{workload}: a
// JSON merge patch (RFC 7386) on the workload's spec, applied as a new
// revision of the Box. If-Match: REVISION refuses the change (412) when the
// Box moved on; Idempotency-Key works as for apply.
func (s *Server) patchWorkload(w http.ResponseWriter, r *http.Request, id Identity) {
	box, workload := r.PathValue("name"), r.PathValue("workload")
	if !id.MayUseBox(box) {
		forbiddenBox(w, id, box)
		return
	}
	var ifRev int64
	if v := strings.Trim(r.Header.Get("If-Match"), `" `); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			writeErr(w, http.StatusBadRequest, CodeInvalid, "If-Match must be a Box revision number")
			return
		}
		ifRev = n
	}
	key := r.Header.Get("Idempotency-Key")
	if len(key) > 128 {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "Idempotency-Key is longer than 128 characters")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, manifest.MaxBytes+1))
	if err != nil || len(body) > manifest.MaxBytes {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "patch body too large or unreadable")
		return
	}
	res, err := s.M.PatchWorkload(box, workload, body, ifRev, key, id.Caller())
	var inv *manifest.Error
	switch {
	case errors.As(err, &inv):
		var b InvalidManifest
		b.Error.Code, b.Error.Message, b.Error.Problems = CodeInvalid, "the patched workload is invalid", inv.Problems
		writeJSON(w, http.StatusBadRequest, b)
	case errors.Is(err, master.ErrInvalidPatch):
		writeErr(w, http.StatusBadRequest, CodeInvalid, err.Error())
	case errors.Is(err, master.ErrStaleRevision):
		writeErr(w, http.StatusPreconditionFailed, CodeConflict, err.Error())
	case errors.Is(err, operation.ErrTargetBusy):
		writeErr(w, http.StatusConflict, CodeConflict, "another operation is in progress for box "+box+"; wait for it or abort it")
	case errors.Is(err, operation.ErrIdempotencyMismatch):
		writeErr(w, http.StatusConflict, CodeConflict, err.Error())
	case err != nil:
		fromError(w, err)
	default:
		writeJSON(w, http.StatusAccepted, ApplyResponse{Result: result(res.Operation, res.Box), Changed: res.Changed})
	}
}
