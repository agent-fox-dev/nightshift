package session

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
)

// Mount registers the session routes on srv, and makes the service the
// source of the status's running sessions.
func (s *Service) Mount(srv *api.Server) {
	srv.Handle("GET /api/v1/sessions/{id}/log", http.HandlerFunc(s.handleLog))
	srv.SetStatusSource("sessions", s.statusSessions)
}

// runningObject is a running session as the status reports it.
type runningObject struct {
	ID        string `json:"id"`
	Item      int64  `json:"item"`
	Workspace string `json:"workspace"`
	Role      string `json:"role"`
	Model     string `json:"model"`
	StartedAt string `json:"started_at"`
	Tokens    int64  `json:"tokens"`
	started   time.Time
}

// statusSessions is the status's sessions member: every session that is
// registered and runs, with its tokens so far, oldest first.
func (s *Service) statusSessions(context.Context) (any, error) {
	s.mu.Lock()
	out := []runningObject{}
	for _, runs := range s.running {
		for r := range runs {
			if !r.listed {
				continue
			}
			out = append(out, runningObject{ID: r.id, Item: r.spec.Item, Workspace: r.item.Workspace, Role: r.spec.Role,
				Model: r.model, StartedAt: r.started.UTC().Format(time.RFC3339), Tokens: r.observed, started: r.started})
		}
	}
	s.mu.Unlock()
	slices.SortFunc(out, func(a, b runningObject) int {
		return cmp.Or(a.started.Compare(b.started), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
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
