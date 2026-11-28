package item

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/gitclone"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
	"github.com/agent-fox-dev/spec/afspec"
)

// MaxComments is the most comments of an issue an import reads; an issue
// with more is imported with the first MaxComments and comments_truncated.
const MaxComments = 1000

// hubTimeout bounds each request an import sends to the hub: a hub that
// takes the connection and gives no answer within it is unavailable.
const hubTimeout = 30 * time.Second

var (
	// ErrConflict is the error for an import its source refuses, and for
	// a source an item of the workspace was already created from.
	ErrConflict = errors.New("conflict")
	// ErrHubUnavailable is the error for an import that needs the hub while
	// the hub is unreachable, refuses the worker token or gives no answer.
	ErrHubUnavailable = errors.New("the hub is unavailable")
	// ErrHub is the error for an import the hub answered with an error, or
	// whose default branch could not be fetched.
	ErrHub = errors.New("hub error")
)

func conflict(format string, args ...any) error {
	return &failure{is: ErrConflict, message: fmt.Sprintf(format, args...)}
}

// Checkout yields a directory holding the tree of the default branch of
// the workspace slug at its tip. The directory is the checkout's until the
// next call for the same workspace.
type Checkout func(ctx context.Context, slug string) (dir string, err error)

// Option configures a Service.
type Option func(*Service)

// WithHub makes the service read issues through hc, and ask it whether the
// hub is available before an import.
func WithHub(hc *hub.Client) Option { return func(s *Service) { s.hub = hc } }

// WithCheckout makes fn the source of the trees a package is imported
// from.
func WithCheckout(fn Checkout) Option { return func(s *Service) { s.checkout = fn } }

// HubCheckout is the Checkout the daemon uses: it reads the head of the
// workspace's default branch, head_sha, from the hub, and brings the clone
// <clonesDir>/<slug>.import to it with gitclone.Sync, fetching from the
// workspace's git URL through runner with a token minted for that fetch. A hub that
// gives no answer is ErrHubUnavailable; an answer of the hub is its
// *hub.Error.
func HubCheckout(hc *hub.Client, ws Workspaces, runner *command.Runner, clonesDir string) Checkout {
	return func(ctx context.Context, slug string) (string, error) {
		w, err := ws.Get(ctx, slug)
		if err != nil {
			return "", err
		}
		hctx, cancel := context.WithTimeout(ctx, hubTimeout)
		hw, err := hc.Workspace(hctx, slug)
		cancel()
		if err != nil {
			return "", noAnswer(ctx, err)
		}
		if hw.HeadSHA == "" {
			return "", fmt.Errorf("the hub names no head of the default branch of %s", slug)
		}
		dir := filepath.Join(clonesDir, slug+".import")
		err = hc.WithFetchToken(ctx, slug, func(token string) error {
			return gitclone.Sync(ctx, gitclone.Options{URL: w.GitURL, Token: token, Dir: dir, Commit: hw.HeadSHA, Runner: runner})
		})
		if err != nil {
			return "", fmt.Errorf("cannot fetch the default branch of %s: %s", slug, strings.TrimPrefix(err.Error(), "gitclone: "))
		}
		return dir, nil
	}
}

// noAnswer is err of a request to the hub, wrapping ErrHubUnavailable
// when the hub gave no answer: err is not an answer of the hub, and ctx,
// the caller's, has not ended.
func noAnswer(ctx context.Context, err error) error {
	var he *hub.Error
	if errors.As(err, &he) || ctx.Err() != nil {
		return err
	}
	return fmt.Errorf("%w: %v", ErrHubUnavailable, err)
}

// hubAvailable reports whether the hub can be asked with the worker token.
func (s *Service) hubAvailable() bool { return s.hub != nil && s.hub.Available(hub.Worker) }

func unavailable() error {
	return &failure{is: ErrHubUnavailable, message: "the hub is unavailable to the worker token"}
}

// fromHub is the error of an import for err of the hub, or of a checkout:
// ErrHubUnavailable for a hub that gave no answer or refused the worker
// token, ErrHub with "<error_type>: <message>" for another answer of the
// hub, and ErrHub with err's text for any other failure. The error of a
// context that ended is kept as it is.
func fromHub(ctx context.Context, err error) error {
	var he *hub.Error
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.As(err, &he) && he.Status == 401:
		return unavailable()
	case errors.As(err, &he):
		name := he.ErrorType
		if name == "" {
			name = he.Code
		}
		if name == "" {
			name = fmt.Sprint(he.Status)
		}
		return &failure{is: ErrHub, message: name + ": " + he.Message}
	case errors.Is(err, ErrHubUnavailable):
		return &failure{is: ErrHubUnavailable, message: err.Error()}
	default:
		return &failure{is: ErrHub, message: err.Error()}
	}
}

// IssueImport is what ImportIssue takes.
type IssueImport struct {
	Workspace string
	Issue     int64
	// NoPlanApproval stores that the item's plan needs no approval.
	NoPlanApproval bool
}

// ImportIssue stores, as Create does, a work item made from the issue
// n.Issue of the forge of the registered workspace n.Workspace: its title
// is the issue's, its kind defect when a label is af:defect or bug,
// ignoring case, and change_request otherwise, and its source the issue
// with up to MaxComments of its comments, oldest first. It refuses, storing
// nothing: an issue an item of the workspace was created from, before any
// request to the hub (ErrConflict); a hub that is not available
// (ErrHubUnavailable); an answer of the hub with an error, or a
// comments_error (ErrHub); a pull request (ErrConflict). A workspace that
// is not registered is ErrNotFound, an issue below 1 ErrInvalid.
func (s *Service) ImportIssue(ctx context.Context, n IssueImport) (Item, error) {
	if err := s.importable(ctx, n.Workspace); err != nil {
		return Item{}, err
	}
	if n.Issue < 1 {
		return Item{}, invalid("issue must be a positive integer")
	}
	already := issueImported(n.Workspace, n.Issue)
	if err := already(ctx, s.db); err != nil {
		return Item{}, err
	}
	if !s.hubAvailable() {
		return Item{}, unavailable()
	}
	read := func(fn func(ctx context.Context) error) error {
		hctx, cancel := context.WithTimeout(ctx, hubTimeout)
		defer cancel()
		if err := fn(hctx); err != nil {
			return fromHub(ctx, noAnswer(ctx, err))
		}
		return nil
	}
	var th hub.IssueThread
	if err := read(func(ctx context.Context) (err error) { th, err = s.hub.Issue(ctx, n.Workspace, n.Issue); return }); err != nil {
		return Item{}, err
	}
	if th.Issue.IsPR {
		return Item{}, conflict("#%d is a pull request", n.Issue)
	}
	if e := th.CommentsError; e != nil {
		return Item{}, &failure{is: ErrHub, message: e.ErrorType + ": " + e.Message}
	}
	comments := th.Comments
	cursor := th.CommentsNextCursor
	for cursor != nil && *cursor != "" && len(comments) < MaxComments {
		var page hub.CommentPage
		if err := read(func(ctx context.Context) (err error) {
			page, err = s.hub.IssueComments(ctx, n.Workspace, n.Issue, *cursor)
			return
		}); err != nil {
			return Item{}, err
		}
		if len(page.Items) == 0 {
			break
		}
		comments, cursor = append(comments, page.Items...), page.NextCursor
	}
	truncated := len(comments) > MaxComments || len(comments) == MaxComments && cursor != nil && *cursor != ""
	comments = comments[:min(len(comments), MaxComments)]
	src := Source{Type: SourceIssue, Issue: n.Issue, URL: th.Issue.URL, Title: th.Issue.Title, Body: th.Issue.Body,
		Labels: th.Issue.Labels, Comments: make([]Comment, 0, len(comments)), CommentsTruncated: truncated}
	for _, c := range comments {
		src.Comments = append(src.Comments, Comment{Author: c.Author.Login, Body: c.Body, CreatedAt: c.CreatedAt})
	}
	kind := KindChangeRequest
	for _, label := range th.Issue.Labels {
		if strings.EqualFold(label, "af:defect") || strings.EqualFold(label, "bug") {
			kind = KindDefect
		}
	}
	title := th.Issue.Title
	if strings.TrimSpace(title) == "" {
		title = fmt.Sprintf("issue #%d", n.Issue)
	}
	return s.insert(ctx, record{workspace: n.Workspace, kind: kind, title: title, planApproval: !n.NoPlanApproval, source: src,
		unique: already})
}

// specNumber is the form of a package's number.
var specNumber = regexp.MustCompile(`^[0-9]{2,}$`)

// ImportSpec stores, as Create does, a work item of the kind spec made
// from the package spec, its number, in .specs of the tip of the default
// branch of the registered workspace ws, with the package's title, its
// plan approved by the package itself, and the source of the package and
// its directory in the repository. It refuses, storing nothing: a package
// an item of the workspace was created from, before any request to the hub
// (ErrConflict); a hub that is not available (ErrHubUnavailable); a tree
// that could not be fetched (ErrHub, or ErrHubUnavailable); a number no
// package has (ErrNotFound); a package that does not load, has a
// validation error, is not active or has no open task (ErrConflict). A
// workspace that is not registered is ErrNotFound, a number that is not
// two or more digits ErrInvalid. One import of a package runs per
// workspace at a time.
func (s *Service) ImportSpec(ctx context.Context, ws, spec string) (Item, error) {
	if err := s.importable(ctx, ws); err != nil {
		return Item{}, err
	}
	if !specNumber.MatchString(spec) {
		return Item{}, invalid("spec must be the number of a package, two or more digits, not %q", spec)
	}
	already := specImported(ws, spec)
	if err := already(ctx, s.db); err != nil {
		return Item{}, err
	}
	if !s.hubAvailable() || s.checkout == nil {
		return Item{}, unavailable()
	}
	defer s.imports.lock(ws)()
	dir, err := s.checkout(ctx, ws)
	if err != nil {
		return Item{}, fromHub(ctx, err)
	}
	pkg, rel, err := findPackage(dir, spec)
	if err != nil {
		return Item{}, err
	}
	title := pkg.Title
	if strings.TrimSpace(title) == "" {
		title = "package " + spec
	}
	return s.insert(ctx, record{workspace: ws, kind: KindSpec, title: title, planApproval: true, unique: already,
		source: Source{Type: SourceSpec, SpecID: pkg.SpecID, SpecName: pkg.SpecName, Dir: rel}})
}

// importable checks the workspace of an import.
func (s *Service) importable(ctx context.Context, ws string) error {
	if ws == "" {
		return invalid("workspace is missing")
	}
	if _, err := s.ws.Get(ctx, ws); errors.Is(err, workspace.ErrNotFound) {
		return notFound("workspace %s is not registered", ws)
	} else if err != nil {
		return err
	}
	return nil
}

// findPackage loads the package spec from .specs of the tree in dir and
// returns it with its directory relative to dir, slash-separated, once it
// validates, is active and has an open task.
func findPackage(dir, spec string) (*afspec.Spec, string, error) {
	root := filepath.Join(dir, afspec.DefaultSpecDirName)
	pkgDir := ""
	// A package whose prd.md does not parse is left out of what
	// DiscoverSpecs finds; its directory still names it, and loading it
	// says what is wrong.
	metas, _ := afspec.DiscoverSpecs(root)
	for _, m := range metas {
		if m.SpecID == spec {
			pkgDir = m.Dir
			break
		}
	}
	if pkgDir == "" {
		entries, _ := os.ReadDir(root)
		for _, e := range entries {
			if e.IsDir() && afspec.IsSpecDirName(e.Name()) && strings.HasPrefix(e.Name(), spec+"_") {
				pkgDir = filepath.Join(root, e.Name())
				break
			}
		}
	}
	if pkgDir == "" {
		return nil, "", notFound("package %s not found on the default branch", spec)
	}
	// The messages name the files as the repository does, not where the
	// daemon keeps its clone.
	inTree := func(err error) string { return strings.ReplaceAll(err.Error(), dir+string(filepath.Separator), "") }
	pkg, err := afspec.LoadSpec(pkgDir)
	if err != nil {
		return nil, "", conflict("package %s does not load: %s", spec, inTree(err))
	}
	res, err := afspec.ValidateInRoot(root, pkg)
	if err != nil {
		return nil, "", conflict("package %s does not load: %s", spec, inTree(err))
	}
	if len(res.Errors) > 0 {
		return nil, "", conflict("package %s does not load: %s: %s", spec, res.Errors[0].Check, res.Errors[0].Message)
	}
	if pkg.Status != string(afspec.PrdFrontmatterV3JsonStatusActive) {
		return nil, "", conflict("package %s is %s, not active", spec, pkg.Status)
	}
	if len(pkg.OpenTasks()) == 0 {
		return nil, "", conflict("package %s has no open task", spec)
	}
	rel, err := filepath.Rel(dir, pkgDir)
	if err != nil {
		return nil, "", err
	}
	return pkg, filepath.ToSlash(rel), nil
}

// issueImported refuses the issue number when an item of the workspace ws,
// in any state, was created from it.
func issueImported(ws string, number int64) func(ctx context.Context, q querier) error {
	return func(ctx context.Context, q querier) error {
		var item int64
		err := q.QueryRowContext(ctx, `SELECT number FROM items WHERE workspace = ? AND json_extract(source, '$.type') = ?
			AND json_extract(source, '$.issue') = ? ORDER BY number LIMIT 1`, ws, SourceIssue, number).Scan(&item)
		return alreadyItem(err, item, fmt.Sprintf("issue #%d", number))
	}
}

// specImported refuses the package spec when an item of the workspace ws,
// in any state, was created from it.
func specImported(ws, spec string) func(ctx context.Context, q querier) error {
	return func(ctx context.Context, q querier) error {
		var item int64
		err := q.QueryRowContext(ctx, `SELECT number FROM items WHERE workspace = ? AND json_extract(source, '$.type') = ?
			AND json_extract(source, '$.spec_id') = ? ORDER BY number LIMIT 1`, ws, SourceSpec, spec).Scan(&item)
		return alreadyItem(err, item, "package "+spec)
	}
}

func alreadyItem(err error, item int64, what string) error {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	}
	return conflict("%s is already item %d", what, item)
}

// slugLocks hands out one mutex per workspace.
type slugLocks struct {
	mu sync.Mutex
	m  map[string]*sync.Mutex
}

// lock locks slug's mutex and returns its unlock.
func (l *slugLocks) lock(slug string) (unlock func()) {
	l.mu.Lock()
	if l.m == nil {
		l.m = map[string]*sync.Mutex{}
	}
	m, ok := l.m[slug]
	if !ok {
		m = &sync.Mutex{}
		l.m[slug] = m
	}
	l.mu.Unlock()
	m.Lock()
	return m.Unlock
}
