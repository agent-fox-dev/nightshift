package stats

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// Mount registers GET /api/v1/stats on srv, behind its client token
// check.
func (s *Service) Mount(srv *api.Server) {
	srv.Handle("GET /api/v1/stats", http.HandlerFunc(s.handleStats))
}

// handleStats is GET /api/v1/stats: the outcome numbers of the workspace
// named by workspace, or of every registered workspace in order of slug,
// over the last days (DefaultDays when absent). A days that is not a
// decimal integer from 1 to MaxDays is 400 invalid_request and a
// workspace that is not registered 404 not_found, before anything is
// counted.
func (s *Service) handleStats(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	days := DefaultDays
	if query.Has("days") {
		raw := query.Get("days")
		n, err := strconv.Atoi(raw)
		if raw == "" || strings.Trim(raw, "0123456789") != "" || err != nil || n < 1 || n > MaxDays {
			api.WriteError(w, http.StatusBadRequest, "invalid_request", "days "+strconv.Quote(raw)+" is not a whole number from 1 to 365")
			return
		}
		days = n
	}
	var slugs []string
	if slug := query.Get("workspace"); slug != "" {
		if _, err := s.c.Workspaces.Get(r.Context(), slug); err != nil {
			writeError(w, r, err)
			return
		}
		slugs = []string{slug}
	} else {
		list, err := s.c.Workspaces.List(r.Context())
		if err != nil {
			writeError(w, r, err)
			return
		}
		for _, ws := range list {
			slugs = append(slugs, ws.Slug)
		}
		slices.Sort(slugs)
	}
	answer := Stats{Days: days, Workspaces: []Outcomes{}}
	for _, slug := range slugs {
		o, err := s.Compute(r.Context(), slug, days)
		if err != nil {
			writeError(w, r, err)
			return
		}
		answer.Workspaces = append(answer.Workspaces, o)
	}
	api.WriteJSON(w, http.StatusOK, answer)
}

// writeError answers err: 404 not_found for a workspace that is not
// registered, 500 internal otherwise. Nothing is answered to a client that
// went away.
func writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case r.Context().Err() != nil:
	case errors.Is(err, workspace.ErrNotFound):
		api.WriteError(w, http.StatusNotFound, "not_found", err.Error())
	default:
		api.WriteError(w, http.StatusInternalServerError, "internal", err.Error())
	}
}
