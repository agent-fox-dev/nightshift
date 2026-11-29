package brief

import (
	"net/http"

	"github.com/agent-fox-dev/nightshift/internal/api"
)

// Mount registers GET /api/v1/brief on srv, behind its client token
// check.
func (s *Service) Mount(srv *api.Server) {
	srv.Handle("GET /api/v1/brief", http.HandlerFunc(s.handleBrief))
}

// handleBrief is GET /api/v1/brief: the brief of the time since the last
// brief written, or of the 24 hours before when there is none, to now. It
// is made also when the daily brief would be left out, and nothing is
// stored and nobody told.
func (s *Service) handleBrief(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := s.c.Clock()
	b, err := func() (Brief, error) {
		thread, err := s.c.Inbox.BriefThread(ctx)
		if err != nil {
			return Brief{}, err
		}
		since, err := s.since(ctx, thread.ID, now)
		if err != nil {
			return Brief{}, err
		}
		return s.Build(ctx, since, now)
	}()
	switch {
	case ctx.Err() != nil:
	case err != nil:
		api.WriteError(w, http.StatusInternalServerError, "internal", err.Error())
	default:
		api.WriteJSON(w, http.StatusOK, b)
	}
}
