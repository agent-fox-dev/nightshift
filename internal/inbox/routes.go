package inbox

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
)

// Mount registers the thread routes on srv, each behind its client token
// check.
func (i *Inbox) Mount(srv *api.Server) {
	srv.Handle("GET /api/v1/threads", http.HandlerFunc(i.handleList))
	srv.Handle("GET /api/v1/threads/{id}", http.HandlerFunc(i.handleShow))
	srv.Handle("POST /api/v1/threads/{id}/read", http.HandlerFunc(i.handleRead))
}

// openDecision is a decision of a thread as the list names it.
type openDecision struct {
	ID       int64  `json:"id"`
	Kind     string `json:"kind"`
	Question string `json:"question"`
}

// threadObject is a thread as the API answers it.
type threadObject struct {
	ID            int64          `json:"id"`
	Path          string         `json:"path"`
	Kind          string         `json:"kind"`
	Workspace     *string        `json:"workspace"`
	Item          *int64         `json:"item"`
	Title         string         `json:"title"`
	Unread        bool           `json:"unread"`
	LastActivity  time.Time      `json:"last_activity"`
	OpenDecisions []openDecision `json:"open_decisions"`
}

func object(th Thread) threadObject {
	obj := threadObject{
		ID:            th.ID,
		Path:          "/api/v1/threads/" + strconv.FormatInt(th.ID, 10),
		Kind:          th.Kind,
		Title:         th.Title,
		Unread:        th.Unread,
		LastActivity:  th.LastActivity.UTC(),
		OpenDecisions: []openDecision{},
	}
	if th.Workspace != "" {
		obj.Workspace = &th.Workspace
	}
	if th.Kind == KindItem {
		obj.Item = &th.Item
	}
	return obj
}

// entryObject is an entry as the API answers it.
type entryObject struct {
	Seq    int64     `json:"seq"`
	Time   time.Time `json:"time"`
	Kind   string    `json:"kind"`
	Text   string    `json:"text"`
	Unread bool      `json:"unread"`
}

// handleList is GET /api/v1/threads.
func (i *Inbox) handleList(w http.ResponseWriter, r *http.Request) {
	// The query is parsed strictly, so that a malformed cursor is refused
	// rather than dropped and read as the first page.
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, r, invalid("the query does not parse: %v", err))
		return
	}
	page, err := i.Threads(r.Context(), Query{View: query.Get("view"), Workspace: query.Get("workspace"), Cursor: query.Get("cursor")})
	if err != nil {
		writeError(w, r, err)
		return
	}
	items := make([]threadObject, 0, len(page.Threads))
	for _, th := range page.Threads {
		items = append(items, object(th))
	}
	var next *string
	if page.Next != "" {
		next = &page.Next
	}
	api.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next})
}

// handleShow is GET /api/v1/threads/{id}: the thread with its entries as
// they were, after which it is read.
func (i *Inbox) handleShow(w http.ResponseWriter, r *http.Request) {
	id, err := threadID(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	th, entries, err := i.Read(r.Context(), id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	list := make([]entryObject, 0, len(entries))
	for _, e := range entries {
		list = append(list, entryObject{Seq: e.Seq, Time: e.Time.UTC(), Kind: e.Kind, Text: e.Text, Unread: e.Unread})
	}
	api.WriteJSON(w, http.StatusOK, struct {
		threadObject
		Entries   []entryObject `json:"entries"`
		Decisions []any         `json:"decisions"`
	}{object(th), list, []any{}})
}

// handleRead is POST /api/v1/threads/{id}/read.
func (i *Inbox) handleRead(w http.ResponseWriter, r *http.Request) {
	id, err := threadID(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	th, err := i.MarkRead(r.Context(), id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	api.WriteJSON(w, http.StatusOK, object(th))
}

// threadID is the route's id: a positive decimal integer, digits only.
func threadID(r *http.Request) (int64, error) {
	raw := r.PathValue("id")
	bad := invalid("the thread id %q is not a positive integer", raw)
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, bad
		}
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id < 1 {
		return 0, bad
	}
	return id, nil
}

// writeError answers err as the thread routes do: 404 not_found for an
// unknown thread or workspace, 400 invalid_request for a refused argument,
// 500 otherwise. Nothing is answered to a client that went away.
func writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case r.Context().Err() != nil:
	case errors.Is(err, ErrNotFound):
		api.WriteError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, ErrInvalid):
		api.WriteError(w, http.StatusBadRequest, "invalid_request", err.Error())
	default:
		api.WriteError(w, http.StatusInternalServerError, "internal", err.Error())
	}
}
