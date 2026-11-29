package note

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/plan"
)

// maxBody bounds the body of a note request; a text of MaxText code
// points takes at most twelve bytes each as JSON escapes them.
const maxBody = 1 << 20

// Mount registers the note route on srv, behind its client token check.
func (s *Service) Mount(srv *api.Server) {
	srv.Handle("POST /api/v1/items/{number}/notes", http.HandlerFunc(s.handleAdd))
}

// deliveryObject is a note's delivery as the API answers it.
type deliveryObject struct {
	Session string    `json:"session"`
	Time    time.Time `json:"time"`
}

// noteObject is a note as the API answers it.
type noteObject struct {
	ID        int64           `json:"id"`
	Item      int64           `json:"item"`
	Text      string          `json:"text"`
	Time      time.Time       `json:"time"`
	Delivered *deliveryObject `json:"delivered"`
}

// Object is nt as the API answers it.
func Object(nt Note) any {
	obj := noteObject{ID: nt.ID, Item: nt.Item, Text: nt.Text, Time: nt.Time.UTC()}
	if d := nt.Delivered; d != nil {
		obj.Delivered = &deliveryObject{Session: d.Session, Time: d.Time.UTC()}
	}
	return obj
}

// handleAdd is POST /api/v1/items/{number}/notes with {text}: the person
// gives the item a note. It answers 201 with the note.
func (s *Service) handleAdd(w http.ResponseWriter, r *http.Request) {
	number, err := pathNumber(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	text, err := noteBody(w, r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	nt, err := s.Add(r.Context(), number, text)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	api.WriteJSON(w, http.StatusCreated, Object(nt))
}

// invalid is ErrInvalid with message.
func invalid(message string) error { return &failure{is: ErrInvalid, message: message} }

// pathNumber is the route's item number: a positive decimal integer,
// digits only.
func pathNumber(r *http.Request) (int64, error) {
	raw := r.PathValue("number")
	bad := invalid("the item number " + strconv.Quote(raw) + " is not a positive integer")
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

// noteBody is the text of the request's body, a JSON object whose one
// member text is a string.
func noteBody(w http.ResponseWriter, r *http.Request) (string, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return "", invalid("the body cannot be read: " + err.Error())
	}
	var members map[string]json.RawMessage
	if json.Unmarshal(raw, &members) != nil || members == nil {
		return "", invalid("the body must be a JSON object")
	}
	for name := range members {
		if name != "text" {
			return "", invalid("a note has no member " + name + "; it has [text]")
		}
	}
	value, ok := members["text"]
	if !ok {
		return "", invalid("a note needs a text")
	}
	var text *string
	if json.Unmarshal(value, &text) != nil || text == nil {
		return "", invalid("text must be a string")
	}
	return *text, nil
}

// writeError answers err: 400 invalid_request for a refused request, 404
// not_found for an unknown item, 409 conflict for an item that has landed
// and for a plan whose decision the person answered (ADR 11), and for a
// hand-over that failed 503 hub_unavailable while the hub is unavailable,
// 502 hub_error for a landing the hub did not withdraw, 500 internal
// otherwise. Nothing is answered to a client that went away.
func (s *Service) writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case r.Context().Err() != nil:
	case errors.Is(err, ErrInvalid):
		api.WriteError(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, item.ErrNotFound):
		api.WriteError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, ErrLanded), errors.Is(err, plan.ErrAnswered):
		api.WriteError(w, http.StatusConflict, "conflict", err.Error())
	case !s.hub.Available(hub.Worker):
		api.WriteError(w, http.StatusServiceUnavailable, "hub_unavailable", err.Error())
	case errors.Is(err, errHub):
		api.WriteError(w, http.StatusBadGateway, "hub_error", err.Error())
	default:
		api.WriteError(w, http.StatusInternalServerError, "internal", err.Error())
	}
}
