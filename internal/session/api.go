package session

import (
	"fmt"
	"io"
	"net/http"

	"github.com/agent-fox-dev/nightshift/internal/api"
)

// Mount registers the session routes on srv.
func (s *Service) Mount(srv *api.Server) {
	srv.Handle("GET /api/v1/sessions/{id}/log", http.HandlerFunc(s.handleLog))
}

// handleLog answers the session's stream as it is now, the lines a running
// session has written so far among them.
func (s *Service) handleLog(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID(id) {
		api.WriteError(w, http.StatusNotFound, "not_found", "no session "+id)
		return
	}
	stream, known, removed, err := s.openStream(r.Context(), id)
	switch {
	case err != nil:
		fmt.Fprintf(s.d.Logger, "session %s: reading its stream: %v\n", id, err)
		api.WriteError(w, http.StatusInternalServerError, "internal", "the stream of session "+id+" cannot be read")
		return
	case !known:
		api.WriteError(w, http.StatusNotFound, "not_found", "no session "+id)
		return
	case removed:
		api.WriteError(w, http.StatusNotFound, "not_found", "the stream of session "+id+" is no longer kept")
		return
	}
	defer stream.Close()
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	io.Copy(w, stream)
}
