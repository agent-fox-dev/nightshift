package sched

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// Mount registers the routes of the pauses on srv, each behind its client
// token check: an item's pause and resume answer the item, a workspace's
// the workspace with its member paused.
func (s *Scheduler) Mount(srv *api.Server) {
	srv.Handle("POST /api/v1/items/{number}/pause", s.itemRoute(s.PauseItem))
	srv.Handle("POST /api/v1/items/{number}/resume", s.itemRoute(s.ResumeItem))
	srv.Handle("POST /api/v1/workspaces/{slug}/pause", s.workspaceRoute(s.PauseWorkspace))
	srv.Handle("POST /api/v1/workspaces/{slug}/resume", s.workspaceRoute(s.ResumeWorkspace))
}

// itemRoute answers the item that change gives for the route's number.
func (s *Scheduler) itemRoute(change func(context.Context, int64) (item.Item, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := r.PathValue("number")
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 1 || strconv.FormatInt(n, 10) != raw {
			api.WriteError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("the item number %q is not a positive integer", raw))
			return
		}
		it, err := change(r.Context(), n)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		api.WriteJSON(w, http.StatusOK, item.Object(it))
	})
}

// workspaceRoute answers the workspace that change gives for the route's
// slug.
func (s *Scheduler) workspaceRoute(change func(context.Context, string) (workspace.Workspace, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slug := r.PathValue("slug")
		ws, err := change(r.Context(), slug)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		obj := s.c.Workspaces.Object(ws)
		s.DecorateWorkspace(slug, obj)
		api.WriteJSON(w, http.StatusOK, obj)
	})
}

// writeError answers err: 404 not_found for an unknown item or workspace,
// 409 conflict for a refusal, 500 otherwise. Nothing is answered to a
// client that went away.
func (s *Scheduler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case r.Context().Err() != nil:
	case errors.Is(err, item.ErrNotFound):
		api.WriteError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, workspace.ErrNotFound):
		api.WriteError(w, http.StatusNotFound, "not_found", "workspace "+r.PathValue("slug")+" is not registered")
	case errors.Is(err, ErrConflict):
		api.WriteError(w, http.StatusConflict, "conflict", err.Error())
	default:
		fmt.Fprintf(s.c.Logger, "%s %s: %v\n", r.Method, r.URL.Path, err)
		api.WriteError(w, http.StatusInternalServerError, "internal", err.Error())
	}
}
