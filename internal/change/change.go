// Package change holds each work item's task fork and change on the hub:
// the fork an item's sessions work in, named i<N> with the branch
// item-<N>, and the one change through which the item reaches its
// workspace, which nightshift opens as a draft because a session's token
// cannot.
package change

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/store"
)

func init() {
	// Per item its workspace and the generation of its fork, and for that
	// generation the fork, its git URL, the branch and the change. A
	// forgotten fork leaves the row with its generation and an empty fork,
	// so that the next fork gets the next name.
	store.Register("change",
		`CREATE TABLE change_items (
			item INTEGER PRIMARY KEY,
			workspace TEXT NOT NULL,
			generation INTEGER NOT NULL,
			fork TEXT NOT NULL DEFAULT '',
			git_url TEXT NOT NULL DEFAULT '',
			branch TEXT NOT NULL DEFAULT '',
			change_number INTEGER NOT NULL DEFAULT 0,
			change_ref TEXT NOT NULL DEFAULT ''
		)`,
	)
}

var (
	// ErrNotFound is the error for an item that has no fork stored.
	ErrNotFound = errors.New("the item has no fork")
	// ErrNoBranch is the error for an item whose fork does not hold the
	// item's branch.
	ErrNoBranch = errors.New("the fork does not hold the item's branch")
	// ErrHubUnavailable is the error while the hub is unreachable or
	// refuses the worker token; nothing was sent.
	ErrHubUnavailable = errors.New("the hub is not available")
)

// The longest purpose of a fork and title and intent of a change the hub
// takes, in characters.
const (
	maxPurpose = 1024
	maxTitle   = 200
	maxIntent  = 16000
)

// Record is an item's fork and change as they are stored.
type Record struct {
	Item      int64
	Workspace string
	// Fork is the slug of the item's task fork, <workspace>--i<N>, or
	// <workspace>--i<N>-<generation> from the second generation on.
	Fork string
	// GitURL is the fork's git remote on the hub.
	GitURL string
	// Branch is the item's branch on the fork, item-<N>.
	Branch string
	// Generation counts the item's forks from 1; Forget makes the next
	// fork one of the next generation.
	Generation int
	// Change is the number of the item's change in Workspace, 0 while it
	// has none; ChangeRef names it for a person, such as demo#3, and
	// ChangeURL is where the hub answers it.
	Change    int64
	ChangeRef string
	ChangeURL string
}

// Service is the items' forks and changes kept in a store. Its methods are
// safe for concurrent use; the calls for one item run one at a time, so
// that an item gets one fork and one change.
type Service struct {
	db    *sql.DB
	log   *event.Log
	hub   *hub.Client
	items *item.Service
	inbox *inbox.Inbox

	// mu guards locks, the lock of each item.
	mu    sync.Mutex
	locks map[int64]*sync.Mutex
}

// New returns the service kept in st, which writes through log, asks the
// hub through h with the worker credential, reads the items from items and
// writes to their threads through in.
func New(st *store.Store, log *event.Log, h *hub.Client, items *item.Service, in *inbox.Inbox) *Service {
	return &Service{db: st.DB(), log: log, hub: h, items: items, inbox: in, locks: map[int64]*sync.Mutex{}}
}

// RegisterWith makes items abandon an item's change on the hub, with the
// abandon's reason, when the item is abandoned.
func (s *Service) RegisterWith(items *item.Service) {
	items.OnAbandon("change", func(ctx context.Context, it item.Item) error {
		return s.Abandon(ctx, it.Number, item.AbandonReason(ctx))
	})
}

// lock takes the lock of the item n and returns its release.
func (s *Service) lock(n int64) func() {
	s.mu.Lock()
	l := s.locks[n]
	if l == nil {
		l = &sync.Mutex{}
		s.locks[n] = l
	}
	s.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// EnsureFork returns the stored fork of the item n, or creates one on the
// hub: i<N>, or i<N>-<g> for the generation g after a Forget, with no
// change opened by a push, and writes the entry fork_created to the
// item's thread. A fork of that name the hub already holds is taken as
// the item's, since a daemon that died after the hub's answer left it.
// While the hub is not available it is ErrHubUnavailable and nothing is
// sent; any other answer of the hub is returned as the hub client's
// error, and nothing is stored.
func (s *Service) EnsureFork(ctx context.Context, n int64) (Record, error) {
	defer s.lock(n)()
	stored, err := s.read(ctx, n)
	if err != nil {
		return Record{}, err
	}
	if stored.Fork != "" {
		return stored, nil
	}
	if !s.hub.Available(hub.Worker) {
		return Record{}, ErrHubUnavailable
	}
	it, err := s.items.Get(ctx, n)
	if err != nil {
		return Record{}, err
	}
	rec := Record{Item: n, Workspace: it.Workspace, Branch: "item-" + strconv.FormatInt(n, 10), Generation: stored.Generation + 1}
	name := "i" + strconv.FormatInt(n, 10)
	if rec.Generation > 1 {
		name += "-" + strconv.Itoa(rec.Generation)
	}
	purpose := cut(fmt.Sprintf("nightshift item %d: %s", n, it.Title), maxPurpose)
	var remote *string
	fork, err := s.hub.CreateFork(ctx, it.Workspace, name, purpose)
	switch {
	case err == nil:
		rec.Fork, remote = fork.Workspace.Slug, fork.Remote
	case answered(err, http.StatusConflict, "conflict"):
		ws, err := s.hub.Workspace(ctx, it.Workspace+"--"+name)
		if err != nil {
			return Record{}, err
		}
		rec.Fork, remote = ws.Slug, ws.HubURL
	default:
		return Record{}, err
	}
	if rec.Fork == "" || remote == nil || *remote == "" {
		return Record{}, fmt.Errorf("the hub named no fork or no git URL for the fork %s of %s", name, it.Workspace)
	}
	rec.GitURL = *remote
	err = s.log.Tx(ctx, func(tx *event.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO change_items (item, workspace, generation, fork, git_url, branch) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (item) DO UPDATE SET workspace = excluded.workspace, generation = excluded.generation, fork = excluded.fork,
				git_url = excluded.git_url, branch = excluded.branch, change_number = 0, change_ref = ''`,
			n, rec.Workspace, rec.Generation, rec.Fork, rec.GitURL, rec.Branch); err != nil {
			return err
		}
		_, err := s.inbox.AppendTx(tx, it.Thread, inbox.Entry{Kind: "fork_created", Text: "task fork " + rec.Fork + " created"})
		return err
	})
	if err != nil {
		return Record{}, err
	}
	return rec, nil
}

// Get returns the stored fork and change of the item n; an item with no
// fork is ErrNotFound.
func (s *Service) Get(ctx context.Context, n int64) (Record, error) {
	rec, err := s.read(ctx, n)
	if err != nil {
		return Record{}, err
	}
	if rec.Fork == "" {
		return Record{}, fmt.Errorf("item %d: %w", n, ErrNotFound)
	}
	return rec, nil
}

// Head returns the commit the item n's branch points at on its fork, as
// the hub holds it. An item with no fork is ErrNotFound, with nothing
// sent; a fork without the branch is ErrNoBranch; while the hub is not
// available it is ErrHubUnavailable.
func (s *Service) Head(ctx context.Context, n int64) (string, error) {
	rec, err := s.Get(ctx, n)
	if err != nil {
		return "", err
	}
	if !s.hub.Available(hub.Worker) {
		return "", ErrHubUnavailable
	}
	ref, err := s.hub.Ref(ctx, rec.Fork, rec.Branch)
	if answered(err, http.StatusNotFound, "ref_not_found") {
		return "", fmt.Errorf("item %d: the branch %s of %s: %w", n, rec.Branch, rec.Fork, ErrNoBranch)
	}
	if err != nil {
		return "", err
	}
	return ref.SHA, nil
}

// Forget drops the stored fork and change of the item n and keeps its
// generation, so that the next EnsureFork creates a fork of the next one;
// it is for a fork the hub no longer holds, and sends nothing. An item
// with no fork changes nothing.
func (s *Service) Forget(ctx context.Context, n int64) error {
	defer s.lock(n)()
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE change_items SET fork = '', git_url = '', branch = '', change_number = 0, change_ref = '' WHERE item = ?`, n)
		return err
	})
}

// OpenDraft returns the item n with its stored change, or opens one on
// the hub: a draft from the item's branch on its fork into its workspace,
// with title cut to 200 characters, intent cut to 16,000 and the agent
// session sessionID where one is given, and writes the entry
// change_opened to the item's thread. A change the hub already holds for
// the branch is taken as the item's. An item with no fork is ErrNotFound;
// while the hub is not available it is ErrHubUnavailable and nothing is
// sent; any other answer of the hub, such as 400 source_not_found for a
// branch not pushed yet, is returned as the hub client's error, and
// nothing is stored.
func (s *Service) OpenDraft(ctx context.Context, n int64, title, intent, sessionID string) (Record, error) {
	defer s.lock(n)()
	rec, err := s.Get(ctx, n)
	if err != nil {
		return Record{}, err
	}
	if rec.Change != 0 {
		return rec, nil
	}
	if !s.hub.Available(hub.Worker) {
		return Record{}, ErrHubUnavailable
	}
	it, err := s.items.Get(ctx, n)
	if err != nil {
		return Record{}, err
	}
	opened, err := s.hub.OpenChange(ctx, rec.Workspace, hub.NewChange{
		Source: hub.ChangeSource{WorkspaceSlug: rec.Fork, Branch: rec.Branch},
		Title:  cut(title, maxTitle), Intent: cut(intent, maxIntent), Draft: true, SessionID: sessionID,
	})
	switch {
	case err == nil:
		rec.Change, rec.ChangeRef = opened.Number, opened.Ref
	case answered(err, http.StatusConflict, "change_exists"):
		// The details name the change the branch has.
		var he *hub.Error
		var existing struct {
			Number int64  `json:"number"`
			Ref    string `json:"ref"`
		}
		if !errors.As(err, &he) || json.Unmarshal(he.Details, &existing) != nil || existing.Number < 1 {
			return Record{}, err
		}
		rec.Change, rec.ChangeRef = existing.Number, existing.Ref
	default:
		return Record{}, err
	}
	if rec.Change < 1 {
		return Record{}, fmt.Errorf("the hub gave the change of the branch %s of %s no number", rec.Branch, rec.Fork)
	}
	if rec.ChangeRef == "" {
		rec.ChangeRef = rec.Workspace + "#" + strconv.FormatInt(rec.Change, 10)
	}
	rec.ChangeURL = s.changeURL(rec.Workspace, rec.Change)
	err = s.log.Tx(ctx, func(tx *event.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE change_items SET change_number = ?, change_ref = ? WHERE item = ?`,
			rec.Change, rec.ChangeRef, n); err != nil {
			return err
		}
		_, err := s.inbox.AppendTx(tx, it.Thread, inbox.Entry{
			Kind: "change_opened", Text: "draft change " + rec.ChangeRef + " opened: " + rec.ChangeURL,
		})
		return err
	})
	if err != nil {
		return Record{}, err
	}
	return rec, nil
}

// Abandon abandons the stored change of the item n on the hub with
// reason, and writes the entry change_abandoned to the item's thread. A
// change the hub holds closed already, abandoned or landed, is done, and
// nothing is written: the hub does not say which of the two it is, and
// an abandon that is carried out again would write the entry again. The
// stored record is kept. An item with no fork or no change has nothing
// to abandon: nil, and nothing is sent. While the hub is not available
// it is ErrHubUnavailable; any other answer of the hub is returned as
// the hub client's error, and no entry is written.
func (s *Service) Abandon(ctx context.Context, n int64, reason string) error {
	defer s.lock(n)()
	rec, err := s.Get(ctx, n)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if rec.Change == 0 {
		return nil
	}
	if !s.hub.Available(hub.Worker) {
		return ErrHubUnavailable
	}
	it, err := s.items.Get(ctx, n)
	if err != nil {
		return err
	}
	_, err = s.hub.AbandonChange(ctx, rec.Workspace, rec.Change, reason)
	if answered(err, http.StatusConflict, "change_closed") {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = s.inbox.Append(ctx, it.Thread, inbox.Entry{Kind: "change_abandoned", Text: "change " + rec.ChangeRef + " abandoned"})
	return err
}

// read is the stored row of the item n as a record: its Fork is empty
// for an item with no fork, with the Generation a Forget kept.
func (s *Service) read(ctx context.Context, n int64) (Record, error) {
	rec := Record{Item: n}
	err := s.db.QueryRowContext(ctx, `SELECT workspace, generation, fork, git_url, branch, change_number, change_ref FROM change_items WHERE item = ?`, n).
		Scan(&rec.Workspace, &rec.Generation, &rec.Fork, &rec.GitURL, &rec.Branch, &rec.Change, &rec.ChangeRef)
	if errors.Is(err, sql.ErrNoRows) {
		return Record{Item: n}, nil
	}
	if err != nil {
		return Record{}, fmt.Errorf("item %d: reading its fork: %w", n, err)
	}
	if rec.Change != 0 {
		rec.ChangeURL = s.changeURL(rec.Workspace, rec.Change)
	}
	return rec, nil
}

// changeURL is where the hub answers the change number of workspace: its
// change object carries no URL of a page.
func (s *Service) changeURL(workspace string, number int64) string {
	return s.hub.Endpoint() + "/api/v1/workspaces/" + workspace + "/changes/" + strconv.FormatInt(number, 10)
}

// answered reports whether err holds the hub's answer status named name.
func answered(err error, status int, name string) bool {
	var he *hub.Error
	return errors.As(err, &he) && he.Status == status && he.Named(name)
}

// cut is s cut to its first n characters.
func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
