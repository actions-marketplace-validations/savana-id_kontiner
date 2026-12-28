package api

import (
	"errors"
	"net/http"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/store"
	"github.com/savana-id/kontiner/sdk"
)

// ConfigResponse answers PUT /api/v1/boxes/{name}/configs/{config}.
type ConfigResponse struct {
	Config sdk.BoxConfigMetadata `json:"config"`
	// Workloads are the workloads of the Box that use the Config.
	Workloads []string `json:"workloads,omitempty"`
	// Rollout is the operation rolling them out with the new contents.
	Rollout *ApplyResponse `json:"rollout,omitempty"`
	// Warning says why they were not rolled out now.
	Warning string `json:"warning,omitempty"`
}

func (s *Server) configRoutes(mux *router) {
	roles := []string{ca.RoleOperator, ca.RoleDeployer}
	mux.HandleFunc("GET /api/v1/configs", s.requireID(list(s.M.ListAllConfigs, func(x master.ConfigSummary) string { return x.Box }), roles...))
	mux.HandleFunc("GET /api/v1/boxes/{name}/configs/{config}", s.requireID(s.getConfig, roles...))
	mux.HandleFunc("PUT /api/v1/boxes/{name}/configs/{config}", s.requireID(s.putConfig, ca.RoleOperator, ca.RoleDeployer, ca.RoleBox))
	mux.HandleFunc("GET /api/v1/boxes/{name}/config-bindings", s.requireID(s.configBindings, ca.RoleOperator, ca.RoleBox))
	mux.HandleFunc("DELETE /api/v1/boxes/{name}/configs/{config}", s.requireID(s.deleteConfig, roles...))
	// A route of its own: a master too old for it refuses instead of
	// deleting whatever is there.
	mux.HandleFunc("DELETE /api/v1/boxes/{name}/configs/{config}/versions/{version}", s.requireID(s.deleteConfig, roles...))
}

// configTarget checks the Box and Config names and the caller's access.
func configTarget(w http.ResponseWriter, r *http.Request, id Identity) (box, name string, ok bool) {
	box, name = r.PathValue("name"), r.PathValue("config")
	if !manifest.ValidName(box) || !manifest.ValidName(name) {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "invalid Box or Config name")
		return "", "", false
	}
	if !id.MayUseBox(box) {
		forbiddenBox(w, id, box)
		return "", "", false
	}
	return box, name, true
}

func (s *Server) getConfig(w http.ResponseWriter, r *http.Request, id Identity) {
	box, name, ok := configTarget(w, r, id)
	if !ok {
		return
	}
	c, err := s.M.GetConfig(box, name)
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// configBindings lists a Box's ExternalConfigs, for the plugin that syncs
// them (the same access as for its Secrets: apiAccess secrets:write).
func (s *Server) configBindings(w http.ResponseWriter, r *http.Request, id Identity) {
	if !s.secretBoxAllowed(w, r, id) {
		return
	}
	box := r.PathValue("name")
	rec, err := s.M.GetBox(box)
	if err != nil {
		fromError(w, err)
		return
	}
	items := make([]sdk.ConfigBinding, 0, len(rec.Bundle.ExternalConfigs))
	for _, ext := range rec.Bundle.ExternalConfigs {
		b := sdk.ConfigBinding{Name: ext.Name, VaultPath: ext.Spec.VaultPath}
		if b.VaultPath == "" {
			b.VaultPath = ext.Name
		}
		if c, err := s.M.GetConfig(box, ext.Name); err == nil {
			meta := master.ConfigMeta(c)
			b.Current = &meta
		} else if !errors.Is(err, store.ErrNotFound) {
			fromError(w, err)
			return
		}
		items = append(items, b)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) putConfig(w http.ResponseWriter, r *http.Request, id Identity) {
	var box, name, writer string
	if id.Role == ca.RoleBox {
		// A sync plugin: only declared ExternalConfigs, with a source.
		if !s.secretBoxAllowed(w, r, id) {
			return
		}
		box, name = r.PathValue("name"), r.PathValue("config")
		writer = id.Caller()
	} else {
		var ok bool
		if box, name, ok = configTarget(w, r, id); !ok {
			return
		}
	}
	if !manifest.ValidName(name) {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "invalid Config name")
		return
	}
	var req sdk.BoxConfigUpdate
	if !decode(w, r, &req) {
		return
	}
	if writer != "" {
		rec, err := s.M.GetBox(box)
		if err != nil {
			fromError(w, err)
			return
		}
		declared := false
		for _, ext := range rec.Bundle.ExternalConfigs {
			declared = declared || ext.Name == name
		}
		if !declared || req.Source == "" || req.SourceVersion == 0 {
			writeErr(w, http.StatusForbidden, CodeForbidden, "Box identity may sync only declared ExternalConfigs, with a source version")
			return
		}
	} else if req.Source != "" || req.SourceVersion != 0 {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "source is reserved for ExternalConfig synchronization")
		return
	}
	if err := master.ValidateConfig(req); err != nil {
		writeErr(w, http.StatusBadRequest, CodeInvalid, err.Error())
		return
	}
	res, err := s.M.PutConfig(box, name, writer, id.Caller(), req)
	if errors.Is(err, manifest.ErrInvalid) {
		invalidManifest(w, err)
		return
	}
	if errors.Is(err, master.ErrStaleConfig) {
		writeErr(w, http.StatusPreconditionFailed, CodeConflict, err.Error())
		return
	}
	if errors.Is(err, master.ErrConfigManaged) {
		writeErr(w, http.StatusConflict, CodeConflict, err.Error())
		return
	}
	if err != nil {
		fromError(w, err)
		return
	}
	reply := ConfigResponse{Config: res.Config, Workloads: res.Users}
	if res.Rollout != nil {
		reply.Rollout = &ApplyResponse{Result: result(res.Rollout.Operation, res.Rollout.Box), Changed: res.Rollout.Changed}
	}
	if res.Busy {
		reply.Warning = busyWarning(box)
	}
	writeJSON(w, http.StatusOK, reply)
}

func (s *Server) deleteConfig(w http.ResponseWriter, r *http.Request, id Identity) {
	box, name, ok := configTarget(w, r, id)
	if !ok {
		return
	}
	var err error
	if v := r.PathValue("version"); v != "" {
		err = s.M.DeleteConfigAt(box, name, v)
	} else {
		err = s.M.DeleteConfig(box, name)
	}
	switch {
	case errors.Is(err, master.ErrStaleConfig):
		writeErr(w, http.StatusPreconditionFailed, CodeConflict, err.Error())
	case errors.Is(err, master.ErrConfigInUse):
		writeErr(w, http.StatusConflict, CodeConflict, err.Error())
	case err != nil && !errors.Is(err, store.ErrNotFound):
		fromError(w, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func busyWarning(box string) string {
	return "another operation is in progress for box " + box +
		": the change is saved, and the workloads using it are rolled out once that operation ends"
}
