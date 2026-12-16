package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
)

// watchMax bounds a long poll on plugin objects (below the SDK's default
// 30s request timeout and the server's write timeout).
const watchMax = 25 * time.Second

// KindRequest is the body of PUT /api/v1/kinds/{kind}.
type KindRequest struct {
	Group   string          `json:"group"`
	Version string          `json:"version"`
	Owner   string          `json:"owner"`
	Schema  json.RawMessage `json:"schema,omitempty"`
}

// StatusRequest is the body of PUT .../objects/{box}/{name}/status.
type StatusRequest struct {
	Status           json.RawMessage `json:"status"`
	ObservedRevision int64           `json:"observedRevision"`
}

func (s *Server) kindRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/kinds", s.requireID(s.listKinds, ca.RoleOperator, ca.RoleDeployer, ca.RoleBox))
	mux.HandleFunc("GET /api/v1/kinds/{kind}", s.requireID(s.getKind, ca.RoleOperator, ca.RoleDeployer, ca.RoleBox))
	mux.HandleFunc("PUT /api/v1/kinds/{kind}", s.requireID(s.putKind, ca.RoleOperator))
	mux.HandleFunc("DELETE /api/v1/kinds/{kind}", s.requireID(s.deleteKind, ca.RoleOperator))
	mux.HandleFunc("GET /api/v1/kinds/{kind}/objects", s.requireID(s.listObjects, ca.RoleOperator, ca.RoleDeployer, ca.RoleBox))
	mux.HandleFunc("PUT /api/v1/kinds/{kind}/objects/{box}/{name}/status", s.requireID(s.putObjectStatus, ca.RoleOperator, ca.RoleBox))
}

func kindError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, master.ErrInvalidKind):
		writeErr(w, http.StatusBadRequest, CodeInvalid, err.Error())
	case errors.Is(err, master.ErrKindInUse):
		writeErr(w, http.StatusConflict, CodeConflict, err.Error())
	default:
		fromError(w, err)
	}
}

func (s *Server) listKinds(w http.ResponseWriter, r *http.Request, id Identity) {
	if id.Role == ca.RoleBox {
		if _, ok := s.pluginCaller(id); !ok {
			writeErr(w, http.StatusForbidden, CodeForbidden, "not a live plugin instance")
			return
		}
	}
	kinds, err := s.M.ListKinds()
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": kinds})
}

func (s *Server) getKind(w http.ResponseWriter, r *http.Request, id Identity) {
	if id.Role == ca.RoleBox {
		if _, ok := s.pluginCaller(id); !ok {
			writeErr(w, http.StatusForbidden, CodeForbidden, "not a live plugin instance")
			return
		}
	}
	def, err := s.M.GetKind(r.PathValue("kind"))
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, def)
}

func (s *Server) putKind(w http.ResponseWriter, r *http.Request, id Identity) {
	var req KindRequest
	if !decode(w, r, &req) {
		return
	}
	def, err := s.M.RegisterKind(master.KindDef{Kind: r.PathValue("kind"), Group: req.Group, Version: req.Version, Owner: req.Owner, Schema: req.Schema}, time.Now())
	if err != nil {
		kindError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, def)
}

func (s *Server) deleteKind(w http.ResponseWriter, r *http.Request, id Identity) {
	if err := s.M.DeleteKind(r.PathValue("kind")); err != nil {
		kindError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// objectAccess decides which Boxes' objects of kind the caller sees:
// operators every Box, deployers the Boxes they may use, and a plugin
// instance every Box when its Box owns the kind. ok is false after an
// error response.
func (s *Server) objectAccess(w http.ResponseWriter, id Identity, def master.KindDef) (boxes func(string) bool, ok bool) {
	switch id.Role {
	case ca.RoleOperator:
		return nil, true
	case ca.RoleDeployer:
		return id.MayUseBox, true
	case ca.RoleBox:
		if rec, live := s.pluginCaller(id); live && rec.Name == def.Owner {
			return nil, true
		}
	}
	writeErr(w, http.StatusForbidden, CodeForbidden, "only the plugin that owns kind "+def.Kind+" ("+def.Owner+") may use its objects")
	return nil, false
}

// listObjects answers GET /api/v1/kinds/{kind}/objects[?box=B][&since=V&wait=D]:
// with wait, it is a long poll that returns when the kind's version is no
// longer since, or after wait (at most 25s) with changed false.
func (s *Server) listObjects(w http.ResponseWriter, r *http.Request, id Identity) {
	def, err := s.M.GetKind(r.PathValue("kind"))
	if err != nil {
		fromError(w, err)
		return
	}
	allowed, ok := s.objectAccess(w, id, def)
	if !ok {
		return
	}
	q := r.URL.Query()
	if box := q.Get("box"); box != "" {
		if !manifest.ValidName(box) {
			writeErr(w, http.StatusBadRequest, CodeInvalid, "invalid Box name")
			return
		}
		prev := allowed
		allowed = func(b string) bool { return b == box && (prev == nil || prev(b)) }
	}
	var since int64
	if v := q.Get("since"); v != "" {
		if since, err = strconv.ParseInt(v, 10, 64); err != nil || since < 0 {
			writeErr(w, http.StatusBadRequest, CodeInvalid, "since must be a version from an earlier list")
			return
		}
	}
	var wait time.Duration
	if v := q.Get("wait"); v != "" {
		if wait, err = time.ParseDuration(v); err != nil || wait < 0 {
			writeErr(w, http.StatusBadRequest, CodeInvalid, "wait must be a duration such as 20s")
			return
		}
	}
	var list master.ObjectList
	if wait > 0 && since > 0 {
		list, err = s.M.WatchObjects(r.Context(), def.Kind, since, min(wait, watchMax), allowed)
	} else {
		list, err = s.M.ListObjects(def.Kind, allowed)
	}
	if err != nil {
		if r.Context().Err() != nil {
			return // the client went away
		}
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) putObjectStatus(w http.ResponseWriter, r *http.Request, id Identity) {
	def, err := s.M.GetKind(r.PathValue("kind"))
	if err != nil {
		fromError(w, err)
		return
	}
	if id.Role != ca.RoleOperator {
		if rec, live := s.pluginCaller(id); !live || rec.Name != def.Owner {
			writeErr(w, http.StatusForbidden, CodeForbidden, "only the plugin that owns kind "+def.Kind+" ("+def.Owner+") may report its status")
			return
		}
	}
	box, name := r.PathValue("box"), r.PathValue("name")
	if !manifest.ValidName(box) || !manifest.ValidName(name) {
		writeErr(w, http.StatusBadRequest, CodeInvalid, "invalid Box or object name")
		return
	}
	var req StatusRequest
	if !decode(w, r, &req) {
		return
	}
	if err := s.M.SetObjectStatus(def.Kind, box, name, req.Status, req.ObservedRevision, time.Now()); err != nil {
		kindError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
