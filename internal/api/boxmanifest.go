package api

import (
	"errors"
	"net/http"

	"github.com/savana-id/kontiner/internal/manifest"
)

// boxManifest serves GET /api/v1/boxes/{name}/manifest: the desired revision
// as a manifest, with the values of env and files as they were applied, and of
// Secrets and Configs only the references.
func (s *Server) boxManifest(w http.ResponseWriter, r *http.Request, id Identity) {
	box := r.PathValue("name")
	if !id.MayUseBox(box) {
		forbiddenBox(w, id, box)
		return
	}
	out, err := s.M.Manifest(box)
	switch {
	case errors.Is(err, manifest.ErrNotRenderable):
		// Not the reason, which can quote the Box.
		writeErr(w, http.StatusConflict, CodeConflict, "this Box "+manifest.ErrNotRenderable.Error())
	case err != nil:
		fromError(w, err)
	default:
		writeJSON(w, http.StatusOK, out)
	}
}
