package inbox

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
)

// maxBody bounds the body of a request to the inbox's routes.
const maxBody = 1 << 20

// Mount registers the thread and decision routes on srv, each behind its
// client token check.
func (i *Inbox) Mount(srv *api.Server) {
	srv.Handle("GET /api/v1/threads", http.HandlerFunc(i.handleList))
	srv.Handle("GET /api/v1/threads/{id}", http.HandlerFunc(i.handleShow))
	srv.Handle("POST /api/v1/threads/{id}/read", http.HandlerFunc(i.handleRead))
	srv.Handle("GET /api/v1/decisions", http.HandlerFunc(i.handleDecisions))
	srv.Handle("GET /api/v1/decisions/{id}", http.HandlerFunc(i.handleDecision))
	srv.Handle("POST /api/v1/decisions/{id}/answer", http.HandlerFunc(i.handleAnswer))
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

// object is th as the API answers it, with open its open decisions.
func object(th Thread, open []Decision) threadObject {
	obj := threadObject{
		ID:            th.ID,
		Path:          threadPath(th.ID),
		Kind:          th.Kind,
		Title:         th.Title,
		Unread:        th.Unread,
		LastActivity:  th.LastActivity.UTC(),
		OpenDecisions: []openDecision{},
	}
	for _, d := range open {
		obj.OpenDecisions = append(obj.OpenDecisions, openDecision{ID: d.ID, Kind: d.Kind, Question: d.Question})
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
	ids := make([]int64, 0, len(page.Threads))
	for _, th := range page.Threads {
		ids = append(ids, th.ID)
	}
	open, err := openDecisionsOf(r.Context(), i.db, ids)
	if err != nil {
		writeError(w, r, err)
		return
	}
	items := make([]threadObject, 0, len(page.Threads))
	for _, th := range page.Threads {
		items = append(items, object(th, open[th.ID]))
	}
	var next *string
	if page.Next != "" {
		next = &page.Next
	}
	api.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next})
}

// handleShow is GET /api/v1/threads/{id}: the thread with its entries and
// its decisions as they were, after which it is read.
func (i *Inbox) handleShow(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "thread")
	if err != nil {
		writeError(w, r, err)
		return
	}
	th, entries, all, err := i.read(r.Context(), id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	list := make([]entryObject, 0, len(entries))
	for _, e := range entries {
		list = append(list, entryObject{Seq: e.Seq, Time: e.Time.UTC(), Kind: e.Kind, Text: e.Text, Unread: e.Unread})
	}
	var open []Decision
	decisions := make([]decisionObject, 0, len(all))
	for _, d := range all {
		if d.State == StateOpen {
			open = append(open, d)
		}
		decisions = append(decisions, decisionOf(d))
	}
	api.WriteJSON(w, http.StatusOK, struct {
		threadObject
		Entries   []entryObject    `json:"entries"`
		Decisions []decisionObject `json:"decisions"`
	}{object(th, open), list, decisions})
}

// handleRead is POST /api/v1/threads/{id}/read.
func (i *Inbox) handleRead(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "thread")
	if err != nil {
		writeError(w, r, err)
		return
	}
	th, err := i.MarkRead(r.Context(), id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	open, err := openDecisionsOf(r.Context(), i.db, []int64{th.ID})
	if err != nil {
		writeError(w, r, err)
		return
	}
	api.WriteJSON(w, http.StatusOK, object(th, open[th.ID]))
}

// evidenceObject is evidence as the API answers it: a label with a URL or
// a text.
type evidenceObject struct {
	Label string `json:"label"`
	URL   string `json:"url,omitempty"`
	Text  string `json:"text,omitempty"`
}

// optionObject is an option of a decision as the API answers it.
type optionObject struct {
	Key             string `json:"key"`
	Does            string `json:"does"`
	CommentRequired bool   `json:"comment_required"`
	Recommended     bool   `json:"recommended"`
}

// answerObject is an answer as the API answers it.
type answerObject struct {
	Option  string    `json:"option"`
	Comment string    `json:"comment"`
	Record  bool      `json:"record"`
	Time    time.Time `json:"time"`
}

func answerOf(a Answer) *answerObject {
	return &answerObject{Option: a.Option, Comment: a.Comment, Record: a.Record, Time: a.Time.UTC()}
}

// decisionObject is a decision as the API answers it.
type decisionObject struct {
	ID           int64            `json:"id"`
	Kind         string           `json:"kind"`
	State        string           `json:"state"`
	Thread       string           `json:"thread"`
	Workspace    *string          `json:"workspace"`
	Item         *int64           `json:"item"`
	Question     string           `json:"question"`
	Evidence     []evidenceObject `json:"evidence"`
	Options      []optionObject   `json:"options"`
	Blocks       string           `json:"blocks"`
	OpenedAt     time.Time        `json:"opened_at"`
	Answer       *answerObject    `json:"answer"`
	ClosedReason *string          `json:"closed_reason"`
	Urgent       bool             `json:"urgent"`
}

func decisionOf(d Decision) decisionObject {
	obj := decisionObject{
		ID: d.ID, Kind: d.Kind, State: d.State, Thread: threadPath(d.Thread),
		Question: d.Question, Evidence: []evidenceObject{}, Options: []optionObject{},
		Blocks: d.Blocks, OpenedAt: d.OpenedAt.UTC(), Urgent: d.Urgent,
	}
	if d.Workspace != "" {
		obj.Workspace = &d.Workspace
	}
	if d.Item != 0 {
		obj.Item = &d.Item
	}
	for _, e := range d.Evidence {
		obj.Evidence = append(obj.Evidence, evidenceObject(e))
	}
	for _, o := range d.Options {
		obj.Options = append(obj.Options, optionObject{Key: o.Key, Does: o.Does, CommentRequired: o.CommentRequired, Recommended: o.Key == d.Recommended})
	}
	if d.Answer != nil {
		obj.Answer = answerOf(*d.Answer)
	}
	if d.State == StateClosed {
		obj.ClosedReason = &d.ClosedReason
	}
	return obj
}

// handleDecisions is GET /api/v1/decisions: the open decisions, or with
// state=all every one, the open urgent ones first, each group oldest
// first.
func (i *Inbox) handleDecisions(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, r, invalid("the query does not parse: %v", err))
		return
	}
	if query.Has("state") && query.Get("state") != "all" {
		writeError(w, r, invalid("state must be all, or absent for the open decisions"))
		return
	}
	page, err := i.Decisions(r.Context(), DecisionQuery{All: query.Has("state"), Cursor: query.Get("cursor")})
	if err != nil {
		writeError(w, r, err)
		return
	}
	items := make([]decisionObject, 0, len(page.Decisions))
	for _, d := range page.Decisions {
		items = append(items, decisionOf(d))
	}
	var next *string
	if page.Next != "" {
		next = &page.Next
	}
	api.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next})
}

// handleDecision is GET /api/v1/decisions/{id}.
func (i *Inbox) handleDecision(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "decision")
	if err != nil {
		writeError(w, r, err)
		return
	}
	d, err := i.Decision(r.Context(), id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	api.WriteJSON(w, http.StatusOK, decisionOf(d))
}

// answerMembers are the members an answer's body may have.
var answerMembers = []string{"option", "comment", "record"}

// handleAnswer is POST /api/v1/decisions/{id}/answer with {option,
// comment?, record?}.
func (i *Inbox) handleAnswer(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "decision")
	if err != nil {
		writeError(w, r, err)
		return
	}
	a, err := decodeAnswer(w, r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	d, err := i.Answer(r.Context(), id, a)
	var answered *AlreadyAnsweredError
	switch {
	case err == nil:
		api.WriteJSON(w, http.StatusOK, decisionOf(d))
	case r.Context().Err() != nil:
	case errors.As(err, &answered):
		api.WriteErrorWith(w, http.StatusConflict, "already_answered", err.Error(), map[string]any{"answer": answerOf(answered.Answer)})
	case errors.As(err, new(*ClosedError)):
		api.WriteError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, ErrUnknownOption):
		api.WriteError(w, http.StatusBadRequest, "unknown_option", err.Error())
	case errors.Is(err, ErrCommentRequired):
		api.WriteError(w, http.StatusBadRequest, "comment_required", err.Error())
	default:
		writeError(w, r, err)
	}
}

// decodeAnswer reads an answer's body: a JSON object with a string
// option and comment and a boolean record, each optional here, since
// Answer refuses a missing option as an unknown one.
func decodeAnswer(w http.ResponseWriter, r *http.Request) (Answer, error) {
	var members map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&members); err != nil || members == nil {
		return Answer{}, invalid("the body must be a JSON object")
	}
	for _, name := range slices.Sorted(maps.Keys(members)) {
		if !slices.Contains(answerMembers, name) {
			return Answer{}, invalid("an answer has no member %s", name)
		}
	}
	var a Answer
	if raw, ok := members["option"]; ok && json.Unmarshal(raw, &a.Option) != nil {
		return Answer{}, invalid("option must be a string")
	}
	if raw, ok := members["comment"]; ok && json.Unmarshal(raw, &a.Comment) != nil {
		return Answer{}, invalid("comment must be a string")
	}
	if raw, ok := members["record"]; ok && json.Unmarshal(raw, &a.Record) != nil {
		return Answer{}, invalid("record must be true or false")
	}
	return a, nil
}

// pathID is the route's id of a thread or a decision, what: a positive
// decimal integer, digits only.
func pathID(r *http.Request, what string) (int64, error) {
	raw := r.PathValue("id")
	bad := invalid("the %s id %q is not a positive integer", what, raw)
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

// writeError answers err as the inbox's routes do: 404 not_found for an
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
