package plan

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

// maxBody bounds the body of a request to the plan route.
const maxBody = 1 << 16

// Mount registers the plan route on srv, behind its client token check.
func (s *Service) Mount(srv *api.Server) {
	srv.Handle("POST /api/v1/items/{number}/plan", http.HandlerFunc(s.handlePlan))
}

// handlePlan is POST /api/v1/items/{number}/plan, with no body or
// {no_plan_approval?}: the person asks for the plan of an item that waits
// in new. It answers the item as the item routes do.
func (s *Service) handlePlan(w http.ResponseWriter, r *http.Request) {
	raw := r.PathValue("number")
	number, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || number < 1 || raw[0] == '+' {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "the item number "+strconv.Quote(raw)+" is not a positive integer")
		return
	}
	noPlanApproval, message := planBody(w, r)
	if message != "" {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", message)
		return
	}
	it, err := s.Request(r.Context(), number, noPlanApproval)
	switch {
	case err == nil:
		api.WriteJSON(w, http.StatusOK, item.Object(it))
	case r.Context().Err() != nil:
		// Nothing is answered to a client that went away.
	case errors.Is(err, ErrNotFound):
		api.WriteError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, ErrConflict):
		api.WriteError(w, http.StatusConflict, "conflict", err.Error())
	default:
		api.WriteError(w, http.StatusInternalServerError, "internal", err.Error())
	}
}

// planBody reads the route's body: nothing, or a JSON object whose one
// member no_plan_approval is true or false. It returns the option, or the
// message that refuses the body.
func planBody(w http.ResponseWriter, r *http.Request) (noPlanApproval bool, refusal string) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return false, "the body cannot be read: " + err.Error()
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return false, ""
	}
	var members map[string]json.RawMessage
	if json.Unmarshal(raw, &members) != nil || members == nil {
		return false, "the body must be empty or a JSON object"
	}
	for name, value := range members {
		if name != "no_plan_approval" {
			return false, "a plan request has no member " + name + "; it has [no_plan_approval]"
		}
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) || json.Unmarshal(value, &noPlanApproval) != nil {
			return false, "no_plan_approval must be true or false"
		}
	}
	return noPlanApproval, ""
}
