package api

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/store"
)

// Revisions per page of a Box's history.
const (
	defaultRevisions = 50
	maxRevisions     = 200
)

// RevisionList is a page of a Box's history, newest first.
type RevisionList struct {
	Items []master.Revision `json:"items"`
	// Next is the before of the following page; it is left out on the last.
	Next int64 `json:"next,omitempty"`
}

func (s *Server) listRevisions(w http.ResponseWriter, r *http.Request, id Identity) {
	box := r.PathValue("name")
	if !id.MayUseBox(box) {
		forbiddenBox(w, id, box)
		return
	}
	var before int64
	limit := defaultRevisions
	var err error
	if v := r.URL.Query().Get("before"); v != "" {
		if before, err = strconv.ParseInt(v, 10, 64); err != nil || before < 1 {
			writeErr(w, http.StatusBadRequest, CodeInvalid, "before must be a revision number")
			return
		}
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > maxRevisions {
			writeErr(w, http.StatusBadRequest, CodeInvalid, fmt.Sprintf("limit must be a number from 1 to %d", maxRevisions))
			return
		}
	}
	items, next, err := s.M.BoxRevisions(box, before, limit)
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, RevisionList{Items: items, Next: next})
}

func (s *Server) getRevision(w http.ResponseWriter, r *http.Request, id Identity) {
	box := r.PathValue("name")
	if !id.MayUseBox(box) {
		forbiddenBox(w, id, box)
		return
	}
	// A number that is none, or above every revision, names no revision.
	n, err := strconv.ParseInt(r.PathValue("revision"), 10, 64)
	if err != nil || n < 1 || n >= 1<<62 {
		fromError(w, fmt.Errorf("box %s revision %s: %w", box, r.PathValue("revision"), store.ErrNotFound))
		return
	}
	items, _, err := s.M.BoxRevisions(box, n+1, 1)
	if err == nil && (len(items) == 0 || items[0].Revision != n) {
		err = fmt.Errorf("box %s revision %d: %w", box, n, store.ErrNotFound)
	}
	if err != nil {
		fromError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, items[0])
}
