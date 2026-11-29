package item

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
)

// maxBody bounds the body of a request to the item routes; a text of
// MaxText code points takes at most four times as many bytes.
const maxBody = 1 << 20

// Mount registers the item routes on srv, each behind its client token
// check.
func (s *Service) Mount(srv *api.Server) {
	srv.Handle("POST /api/v1/items", http.HandlerFunc(s.handleCreate))
	srv.Handle("POST /api/v1/items/import", http.HandlerFunc(s.handleImport))
	srv.Handle("GET /api/v1/items", http.HandlerFunc(s.handleList))
	srv.Handle("GET /api/v1/items/{number}", http.HandlerFunc(s.handleShow))
	srv.Handle("POST /api/v1/items/{number}/abandon", http.HandlerFunc(s.handleAbandon))
}

// waitingObject is the decision an item waits on as the API answers it.
type waitingObject struct {
	ID       int64  `json:"id"`
	Kind     string `json:"kind"`
	Question string `json:"question"`
}

// itemObject is an item as the API answers it.
type itemObject struct {
	Number       int64          `json:"number"`
	Workspace    string         `json:"workspace"`
	Kind         string         `json:"kind"`
	Title        string         `json:"title"`
	State        string         `json:"state"`
	StateSince   time.Time      `json:"state_since"`
	CreatedAt    time.Time      `json:"created_at"`
	PlanApproval bool           `json:"plan_approval"`
	Source       map[string]any `json:"source"`
	Parent       *int64         `json:"parent"`
	Children     []int64        `json:"children"`
	Thread       string         `json:"thread"`
	WaitingOn    *waitingObject `json:"waiting_on"`
	WaitsFor     *string        `json:"waits_for"`
	Markers      []string       `json:"markers"`
}

// object is it as the API answers it: with the whole of its source when
// full, and otherwise with what names it.
func object(it Item, full bool) itemObject {
	obj := itemObject{
		Number: it.Number, Workspace: it.Workspace, Kind: it.Kind, Title: it.Title, State: it.State,
		StateSince: it.StateSince.UTC(), CreatedAt: it.CreatedAt.UTC(), PlanApproval: it.PlanApproval,
		Source: sourceObject(it.Source, full), Children: it.Children, Thread: inbox.ThreadPath(it.Thread), Markers: it.Markers,
	}
	if obj.Children == nil {
		obj.Children = []int64{}
	}
	if obj.Markers == nil {
		obj.Markers = []string{}
	}
	if it.Parent != 0 {
		obj.Parent = &it.Parent
	}
	if w := it.WaitingOn; w != nil {
		obj.WaitingOn = &waitingObject{ID: w.ID, Kind: w.Kind, Question: w.Question}
	}
	if it.WaitsFor != "" {
		obj.WaitsFor = &it.WaitsFor
	}
	return obj
}

// Object is it as GET /api/v1/items/{number} answers it, for a package
// whose route answers with the item.
func Object(it Item) any { return object(it, true) }

// sourceObject is src as the API answers it, by its type.
func sourceObject(src Source, full bool) map[string]any {
	obj := map[string]any{"type": src.Type}
	switch src.Type {
	case SourceText:
		if full {
			obj["text"] = src.Text
		}
	case SourceIssue:
		obj["issue"], obj["url"] = src.Issue, src.URL
		if full {
			labels, comments := src.Labels, src.Comments
			if labels == nil {
				labels = []string{}
			}
			if comments == nil {
				comments = []Comment{}
			}
			obj["title"], obj["body"], obj["labels"], obj["comments"] = src.Title, src.Body, labels, comments
			obj["comments_truncated"] = src.CommentsTruncated
		}
	case SourceSpec:
		obj["spec_id"], obj["spec_name"] = src.SpecID, src.SpecName
		if full {
			obj["dir"] = src.Dir
		}
	case SourceItem:
		obj["item"] = src.Item
		if full {
			obj["text"] = src.Text
		}
	}
	return obj
}

// createMembers are the members the body of a creation may have.
var createMembers = []string{"workspace", "text", "kind", "no_plan_approval"}

// handleCreate is POST /api/v1/items with {workspace, text, kind?,
// no_plan_approval?}.
func (s *Service) handleCreate(w http.ResponseWriter, r *http.Request) {
	members, err := decodeObject(w, r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	var n NewItem
	for _, name := range slices.Sorted(maps.Keys(members)) {
		raw := members[name]
		switch name {
		case "workspace":
			err = member(raw, &n.Workspace, "workspace must be a string")
		case "text":
			err = member(raw, &n.Text, "text must be a string")
		case "kind":
			err = member(raw, &n.Kind, "kind must be a string")
		case "no_plan_approval":
			err = member(raw, &n.NoPlanApproval, "no_plan_approval must be true or false")
		default:
			err = invalid("an item has no member %s; it has %v", name, createMembers)
		}
		if err != nil {
			writeError(w, r, err)
			return
		}
	}
	it, err := s.Create(r.Context(), n)
	if err != nil {
		writeError(w, r, err)
		return
	}
	api.WriteJSON(w, http.StatusCreated, object(it, true))
}

// importMembers are the members the body of an import may have.
var importMembers = []string{"workspace", "issue", "spec", "no_plan_approval"}

// handleImport is POST /api/v1/items/import with {workspace, issue,
// no_plan_approval?} or {workspace, spec}.
func (s *Service) handleImport(w http.ResponseWriter, r *http.Request) {
	members, err := decodeObject(w, r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	var ws, spec string
	var issue int64
	var noPlanApproval bool
	for _, name := range slices.Sorted(maps.Keys(members)) {
		raw := members[name]
		switch name {
		case "workspace":
			err = member(raw, &ws, "workspace must be a string")
		case "issue":
			if err = member(raw, &issue, "issue must be a positive integer"); err == nil && issue < 1 {
				err = invalid("issue must be a positive integer")
			}
		case "spec":
			err = member(raw, &spec, "spec must be a string of two or more digits, such as \"04\"")
		case "no_plan_approval":
			err = member(raw, &noPlanApproval, "no_plan_approval must be true or false")
		default:
			err = invalid("an import has no member %s; it has %v", name, importMembers)
		}
		if err != nil {
			writeError(w, r, err)
			return
		}
	}
	_, byIssue := members["issue"]
	_, bySpec := members["spec"]
	_, planned := members["no_plan_approval"]
	var it Item
	switch {
	case byIssue == bySpec:
		err = invalid("an import names an issue or a spec, and not both")
	case bySpec && planned:
		err = invalid("no_plan_approval is for an issue; a package's plan needs no approval")
	case ws == "":
		err = invalid("workspace is missing")
	case byIssue:
		it, err = s.ImportIssue(r.Context(), IssueImport{Workspace: ws, Issue: issue, NoPlanApproval: noPlanApproval})
	default:
		it, err = s.ImportSpec(r.Context(), ws, spec)
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	api.WriteJSON(w, http.StatusCreated, object(it, true))
}

// member reads the JSON raw into v, refusing it with message.
func member(raw json.RawMessage, v any, message string) error {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, v) != nil {
		return invalid("%s", message)
	}
	return nil
}

// decodeObject reads a body that is a JSON object.
func decodeObject(w http.ResponseWriter, r *http.Request) (map[string]json.RawMessage, error) {
	var members map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&members); err != nil || members == nil {
		return nil, invalid("the body must be a JSON object")
	}
	return members, nil
}

// handleList is GET /api/v1/items, with workspace and state to select.
func (s *Service) handleList(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, r, invalid("the query does not parse: %v", err))
		return
	}
	items, err := s.List(r.Context(), Filter{Workspace: query.Get("workspace"), State: query.Get("state")})
	if err != nil {
		writeError(w, r, err)
		return
	}
	list := make([]itemObject, 0, len(items))
	for _, it := range items {
		list = append(list, object(it, false))
	}
	api.WriteJSON(w, http.StatusOK, map[string]any{"items": list})
}

// handleShow is GET /api/v1/items/{number}.
func (s *Service) handleShow(w http.ResponseWriter, r *http.Request) {
	number, err := pathNumber(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	it, err := s.Get(r.Context(), number)
	if err != nil {
		writeError(w, r, err)
		return
	}
	api.WriteJSON(w, http.StatusOK, object(it, true))
}

// handleAbandon is POST /api/v1/items/{number}/abandon, with no body or
// {reason?}.
func (s *Service) handleAbandon(w http.ResponseWriter, r *http.Request) {
	number, err := pathNumber(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeError(w, r, invalid("the body cannot be read: %v", err))
		return
	}
	var reason string
	if len(bytes.TrimSpace(raw)) > 0 {
		var members map[string]json.RawMessage
		if json.Unmarshal(raw, &members) != nil || members == nil {
			writeError(w, r, invalid("the body must be empty or a JSON object"))
			return
		}
		for _, name := range slices.Sorted(maps.Keys(members)) {
			if name != "reason" {
				writeError(w, r, invalid("an abandon has no member %s; it has [reason]", name))
				return
			}
			if err := member(members[name], &reason, "reason must be a string"); err != nil {
				writeError(w, r, err)
				return
			}
		}
	}
	it, err := s.Abandon(r.Context(), number, reason)
	if err != nil {
		writeError(w, r, err)
		return
	}
	api.WriteJSON(w, http.StatusOK, object(it, true))
}

// pathNumber is the route's item number: a positive decimal integer,
// digits only.
func pathNumber(r *http.Request) (int64, error) {
	raw := r.PathValue("number")
	bad := invalid("the item number %q is not a positive integer", raw)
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

// writeError answers err as the item routes do: 404 not_found for an
// unknown item, workspace or package, 400 invalid_request for a refused
// argument, 409 conflict for a move the item's state does not allow and
// for a refused import, 502 hub_error for an import the hub answered with
// an error, 503 hub_unavailable for an import without the hub, 500
// otherwise. Nothing is answered to a client that went away.
func writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case r.Context().Err() != nil:
	case errors.Is(err, ErrNotFound), errors.Is(err, inbox.ErrNotFound):
		api.WriteError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, ErrInvalid), errors.Is(err, inbox.ErrInvalid):
		api.WriteError(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, ErrTransition), errors.Is(err, ErrConflict):
		api.WriteError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, ErrHubUnavailable):
		api.WriteError(w, http.StatusServiceUnavailable, "hub_unavailable", err.Error())
	case errors.Is(err, ErrHub):
		api.WriteError(w, http.StatusBadGateway, "hub_error", err.Error())
	default:
		api.WriteError(w, http.StatusInternalServerError, "internal", err.Error())
	}
}
