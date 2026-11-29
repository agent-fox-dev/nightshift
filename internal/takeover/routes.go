package takeover

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

// Mount registers the take-over route on srv, behind its client token
// check.
func (s *Service) Mount(srv *api.Server) {
	srv.Handle("POST /api/v1/items/{number}/take-over", http.HandlerFunc(s.handleTakeOver))
}

// resultObject is a take-over's answer as the API gives it.
type resultObject struct {
	Item    any    `json:"item"`
	GitURL  string `json:"git_url"`
	Branch  string `json:"branch"`
	Version int    `json:"version"`
}

// handleTakeOver is POST /api/v1/items/{number}/take-over: the person
// takes the item over. It answers 200 with the item, where to push and
// the version it was taken over at.
func (s *Service) handleTakeOver(w http.ResponseWriter, r *http.Request) {
	number, err := pathNumber(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	res, err := s.TakeOver(r.Context(), number, ViaCommand)
	if err != nil {
		writeError(w, r, err)
		return
	}
	api.WriteJSON(w, http.StatusOK, resultObject{Item: item.Object(res.Item), GitURL: res.GitURL, Branch: res.Branch,
		Version: res.Version})
}

// pathNumber is the route's item number: a positive decimal integer,
// digits only.
func pathNumber(r *http.Request) (int64, error) {
	raw := r.PathValue("number")
	bad := &failure{is: ErrInvalid, message: "the item number " + strconv.Quote(raw) + " is not a positive integer"}
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, bad
		}
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 1 {
		return 0, bad
	}
	return n, nil
}

// writeError answers err: 400 invalid_request for a malformed number, 404
// not_found for an unknown item, 409 conflict for an item that cannot be
// taken over, 503 hub_unavailable and 502 hub_error for a version that
// cannot be read, 500 internal otherwise. Nothing is answered to a client
// that went away.
func writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case r.Context().Err() != nil:
	case errors.Is(err, ErrInvalid):
		api.WriteError(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, item.ErrNotFound):
		api.WriteError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, ErrEnded), errors.Is(err, ErrNoChange), errors.Is(err, ErrTakenOver):
		api.WriteError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, ErrHubUnavailable):
		api.WriteError(w, http.StatusServiceUnavailable, "hub_unavailable", err.Error())
	case errors.Is(err, ErrHub):
		api.WriteError(w, http.StatusBadGateway, "hub_error", err.Error())
	default:
		api.WriteError(w, http.StatusInternalServerError, "internal", err.Error())
	}
}
