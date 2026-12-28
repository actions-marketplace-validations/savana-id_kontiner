package api

import (
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/store"
	"github.com/savana-id/kontiner/sdk"
)

func (s *Server) secretRoutes(mux *router) {
	mux.HandleFunc("GET /api/v1/external-secrets", s.requireID(list(s.M.ListExternalSecrets, func(x master.ExternalSecretSummary) string { return x.Box }), ca.RoleOperator, ca.RoleDeployer))
	mux.HandleFunc("GET /api/v1/secrets", s.requireID(list(s.M.ListAllSecrets, func(x master.SecretSummary) string { return x.Box }), ca.RoleOperator, ca.RoleDeployer))
	mux.HandleFunc("GET /api/v1/boxes/{name}/secrets", s.requireID(s.listSecrets, ca.RoleOperator, ca.RoleDeployer))
	mux.HandleFunc("GET /api/v1/boxes/{name}/secret-bindings", s.requireID(s.secretBindings, ca.RoleOperator, ca.RoleBox))
	mux.HandleFunc("PUT /api/v1/boxes/{name}/secrets/{secret}", s.requireID(s.putSecret, ca.RoleOperator, ca.RoleDeployer, ca.RoleBox))
	mux.HandleFunc("DELETE /api/v1/boxes/{name}/secrets/{secret}", s.requireID(s.deleteSecret, ca.RoleOperator, ca.RoleDeployer))
	mux.HandleFunc("POST /api/v1/nodes/{name}/instance-material/{instance}", s.requireID(s.instanceMaterial, ca.RoleWorker))
}

func (s *Server) secretBoxAllowed(w http.ResponseWriter, r *http.Request, id Identity) bool {
	target := r.PathValue("name")
	if !manifest.ValidName(target) {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "invalid Box name")
		return false
	}
	if id.Role != ca.RoleBox {
		if id.MayUseBox(target) {
			return true
		}
	} else if !master.SystemBox(target) {
		if rec, ok := s.pluginCaller(id); ok {
			scope := rec.Bundle.APIAccess
			if scope.Scope == manifest.ScopeSecretsWrite && len(scope.Boxes) == 1 && scope.Boxes[0] == target {
				return true
			}
		}
	}
	forbiddenBox(w, id, target)
	return false
}

// pluginCaller returns the plugin Box of a box:NAME identity when it is a
// live instance of a plugin Box (a central operator) with API access.
func (s *Server) pluginCaller(id Identity) (master.BoxRecord, bool) {
	c, ok := s.boxCaller(id)
	if !ok || c.agentOf != "" {
		return master.BoxRecord{}, false
	}
	return c.rec, true
}

// boxCaller describes a live instance with an API identity.
type boxCaller struct {
	rec master.BoxRecord
	// agentOf is the plugin whose per-Box agent the instance is; "" for an
	// instance of a plugin Box.
	agentOf string
}

// boxCaller checks a box:NAME identity: a live instance of its Box's
// current revision with API access (a plugin Box's workload or a plugin's
// agent), on an unfenced node, issued under the current control-plane
// epoch.
func (s *Server) boxCaller(id Identity) (boxCaller, bool) {
	if id.Role != ca.RoleBox || len(id.Cert.Subject.OrganizationalUnit) != 1 {
		return boxCaller{}, false
	}
	instance, epoch, _ := strings.Cut(id.Cert.Subject.OrganizationalUnit[0], "/")
	if epoch != strconv.FormatInt(s.controlPlaneEpoch(), 10) {
		return boxCaller{}, false
	}
	a, err := s.M.InstanceAssignment(instance)
	if err != nil || "box:"+a.Box != id.Name || !a.APIAccess || a.Stop {
		return boxCaller{}, false
	}
	node, nerr := s.M.Nodes.Get(a.Node)
	rec, rerr := s.M.GetBox(a.Box)
	if nerr != nil || node.Fenced || node.FenceEpoch != a.PlacedEpoch || rerr != nil {
		return boxCaller{}, false
	}
	if plugin, ok := rec.CurrentAgentAssignment(a); ok {
		return boxCaller{rec: rec, agentOf: plugin}, true
	}
	if rec.CurrentPluginAssignment(a) && rec.Bundle.APIAccess != nil {
		return boxCaller{rec: rec}, true
	}
	return boxCaller{}, false
}

func secretNames(bundle manifest.Bundle) map[string]bool {
	refs := map[string]bool{}
	for _, ext := range bundle.ExternalSecrets {
		refs[ext.Name] = true
	}
	for _, w := range bundle.Workloads {
		for _, m := range w.Spec.Secrets {
			if manifest.ValidName(m.Ref) {
				refs[m.Ref] = true
			}
		}
	}
	for _, i := range bundle.Ingresses {
		if manifest.ValidName(i.Spec.TLSRef) {
			refs[i.Spec.TLSRef] = true
		}
	}
	return refs
}

func (s *Server) listSecrets(w http.ResponseWriter, r *http.Request, id Identity) {
	if !s.secretBoxAllowed(w, r, id) {
		return
	}
	items, err := s.M.ListSecrets(r.PathValue("name"))
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) secretBindings(w http.ResponseWriter, r *http.Request, id Identity) {
	if !s.secretBoxAllowed(w, r, id) {
		return
	}
	box := r.PathValue("name")
	rec, err := s.M.GetBox(box)
	if err != nil {
		fromError(w, err)
		return
	}
	items, err := s.M.ListSecrets(box)
	if err != nil {
		fromError(w, err)
		return
	}
	byName := map[string]*sdk.SecretMetadata{}
	for i := range items {
		byName[items[i].Name] = &items[i]
	}
	refs := secretNames(rec.Bundle)
	bindings := make([]sdk.SecretBinding, 0, len(refs))
	paths := map[string]*string{}
	for _, ext := range rec.Bundle.ExternalSecrets {
		path := ext.Spec.VaultPath
		paths[ext.Name] = &path
	}
	for name := range refs {
		bindings = append(bindings, sdk.SecretBinding{Name: name, VaultPath: paths[name], Current: byName[name]})
	}
	sort.Slice(bindings, func(i, j int) bool { return bindings[i].Name < bindings[j].Name })
	writeJSON(w, http.StatusOK, map[string]any{"items": bindings})
}

func (s *Server) putSecret(w http.ResponseWriter, r *http.Request, id Identity) {
	if !s.secretBoxAllowed(w, r, id) {
		return
	}
	box, name := r.PathValue("name"), r.PathValue("secret")
	if !manifest.ValidName(name) {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "invalid Secret name")
		return
	}
	var req sdk.SecretUpdate
	if !decode(w, r, &req) {
		return
	}
	var writer string
	if id.Role == ca.RoleBox {
		rec, err := s.M.GetBox(box)
		if err != nil {
			fromError(w, err)
			return
		}
		if !secretNames(rec.Bundle)[name] || req.Source == "" {
			writeErr(w, http.StatusForbidden, CodeForbidden, "Box identity may sync only declared Secrets")
			return
		}
		writer = id.Caller()
	} else if req.Source != "" || req.SourceVersion != 0 {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "source is reserved for Box synchronization")
		return
	}
	if err := master.ValidateSecret(req); err != nil {
		writeErr(w, http.StatusBadRequest, CodeInvalid, err.Error())
		return
	}
	meta, err := s.M.PutSecret(box, name, writer, req)
	if err != nil {
		fromError(w, err)
		return
	}
	// Roll out the workloads using it if it changed (the Secret is saved
	// whatever happens next).
	reply := SecretResponse{SecretMetadata: meta, Workloads: s.M.SecretUsers(box, name)}
	if len(reply.Workloads) > 0 {
		res, err := s.M.RefreshBox(box, id.Caller())
		switch {
		case err != nil:
			reply.Warning = "the Secret is saved, but its workloads could not be rolled out: " + err.Error()
		case res.Busy:
			reply.Warning = busyWarning(box)
		case res.Rollout != nil:
			reply.Rollout = &ApplyResponse{Result: result(res.Rollout.Operation, res.Rollout.Box), Changed: res.Rollout.Changed}
		}
	}
	writeJSON(w, http.StatusOK, reply)
}

func (s *Server) deleteSecret(w http.ResponseWriter, r *http.Request, id Identity) {
	if !s.secretBoxAllowed(w, r, id) {
		return
	}
	name := r.PathValue("secret")
	if !manifest.ValidName(name) {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "invalid Secret name")
		return
	}
	if err := s.M.DeleteSecret(r.PathValue("name"), name); err != nil && !errors.Is(err, store.ErrNotFound) {
		fromError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// SecretResponse answers PUT /api/v1/boxes/{name}/secrets/{secret}: the
// Secret's metadata, as before, and the rollout of the workloads using it.
type SecretResponse struct {
	sdk.SecretMetadata
	Workloads []string       `json:"workloads,omitempty"`
	Rollout   *ApplyResponse `json:"rollout,omitempty"`
	Warning   string         `json:"warning,omitempty"`
}

type InstanceMaterialRequest struct {
	PlacementGeneration uint64 `json:"placementGeneration"`
	ControlPlaneEpoch   int64  `json:"controlPlaneEpoch"`
	CSR                 string `json:"csr,omitempty"`
}

type InstanceMaterial struct {
	Secrets           map[string]map[string][]byte `json:"secrets,omitempty"`
	ControlPlaneEpoch int64                        `json:"controlPlaneEpoch"`
	CertificateResponse
}

func (s *Server) instanceMaterial(w http.ResponseWriter, r *http.Request, id Identity) {
	fence, ok := s.ownUnfencedNode(w, r, id)
	if !ok {
		return
	}
	var req InstanceMaterialRequest
	if !decode(w, r, &req) || !s.currentEpoch(w, req.ControlPlaneEpoch) {
		return
	}
	a, err := s.M.InstanceAssignment(r.PathValue("instance"))
	if err != nil {
		fromError(w, err)
		return
	}
	if a.Node != id.Name || a.Stop || a.PlacedEpoch != fence || a.PlacementGeneration != req.PlacementGeneration {
		writeErr(w, http.StatusForbidden, CodeForbidden, "material requires an active assignment on this node")
		return
	}
	reply := InstanceMaterial{Secrets: map[string]map[string][]byte{}, ControlPlaneEpoch: req.ControlPlaneEpoch}
	refs := make([]string, 0, len(a.Spec.Secrets)+len(a.Spec.SecretEnvFrom)+len(a.Spec.ImagePullSecrets))
	for _, m := range a.Spec.Secrets {
		refs = append(refs, m.Ref)
	}
	for _, m := range a.Spec.SecretEnvFrom {
		refs = append(refs, m.Ref)
	}
	// Pull credentials go only to the node assigned to run the image.
	for _, m := range a.Spec.ImagePullSecrets {
		refs = append(refs, m.Ref)
	}
	for _, ref := range refs {
		if !manifest.ValidName(ref) {
			continue
		}
		if _, ok := reply.Secrets[ref]; ok {
			continue
		}
		values, err := s.M.SecretValues(a.Box, ref)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			fromError(w, err)
			return
		}
		reply.Secrets[ref] = values
	}
	if req.CSR != "" {
		box, err := s.M.GetBox(a.Box)
		if err != nil {
			fromError(w, err)
			return
		}
		_, agent := box.CurrentAgentAssignment(a)
		if !box.CurrentPluginAssignment(a) && !agent {
			writeErr(w, http.StatusForbidden, CodeForbidden, "Box API access is disabled")
			return
		}
		cert, err := s.M.CA.SignBoxCSR([]byte(req.CSR), a.Box, a.InstanceID, strconv.FormatInt(req.ControlPlaneEpoch, 10))
		if err != nil {
			writeErr(w, http.StatusBadRequest, CodeInvalid, "invalid instance CSR")
			return
		}
		s.audit(id, "issue API identity for box "+a.Box+" instance "+a.InstanceID)
		reply.Certificate = string(cert)
		reply.CACertificate = string(s.M.CA.CertPEM())
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, reply)
}
