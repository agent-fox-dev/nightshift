package hubtest

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Repository is a real git repository the hub serves over smart HTTP at
// /git/<org>/<slug>.git, as Parley serves a workspace's repository. It
// starts as a copy of the fixture: README.md and .gitignore in a first
// commit, main.go added in a second, on the branch main.
type Repository struct {
	hub       *Hub
	org, slug string
	root      string // GIT_PROJECT_ROOT of the repository's git http-backend
	backend   *cgi.Handler
	// answer and pushAnswer are guarded by hub.mu.
	answer, pushAnswer int
}

// AddRepository gives the hub a repository at /git/<org>/<slug>.git, a
// fresh copy of the fixture in a directory of the test's own.
func (h *Hub) AddRepository(t testing.TB, org, slug string) *Repository {
	t.Helper()
	fixture.once.Do(func() { fixture.files, fixture.err = buildFixture() })
	if fixture.err != nil {
		t.Fatalf("hubtest: building the repository fixture: %v", fixture.err)
	}
	root := t.TempDir()
	dir := filepath.Join(root, org, slug+".git")
	for _, f := range fixture.files {
		path := filepath.Join(dir, f.path)
		var err error
		if f.dir {
			err = os.MkdirAll(path, 0o755)
		} else {
			err = os.WriteFile(path, f.data, f.mode)
		}
		if err != nil {
			t.Fatalf("hubtest: copying the repository fixture: %v", err)
		}
	}
	if err := h.serveRepository(org, slug, root); err != nil {
		t.Fatalf("hubtest: %v", err)
	}
	return h.Repository(org, slug)
}

// serveRepository makes the hub serve the bare repository at
// <root>/<org>/<slug>.git at /git/<org>/<slug>.git.
func (h *Hub) serveRepository(org, slug, root string) error {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		return err
	}
	r := &Repository{
		hub: h, org: org, slug: slug, root: root,
		backend: &cgi.Handler{
			Path: gitBin,
			Args: []string{"http-backend"},
			Root: "/git",
			Env: append([]string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"},
				isolatedGitEnv...),
			Logger: log.New(io.Discard, "", 0),
			Stderr: io.Discard,
		},
	}
	h.mu.Lock()
	if h.repos == nil {
		h.repos = map[string]*Repository{}
	}
	h.repos[r.Path()] = r
	h.mu.Unlock()
	return nil
}

// Repository is the repository at /git/<org>/<slug>.git, or nil.
func (h *Hub) Repository(org, slug string) *Repository {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.repos["/git/"+org+"/"+slug+".git"]
}

// Path is the repository's path on the hub, /git/<org>/<slug>.git.
func (r *Repository) Path() string { return "/git/" + r.org + "/" + r.slug + ".git" }

// URL is the repository's remote, as Parley's hub_url names it.
func (r *Repository) URL() string { return r.hub.URL() + r.Path() }

// Dir is the bare repository on disk.
func (r *Repository) Dir() string { return filepath.Join(r.root, r.org, r.slug+".git") }

// SetAnswer scripts the repository's git endpoint: 0 serves git, Hang
// holds every request until the client gives up or the hub stops, and any
// other status answers every request with it.
func (r *Repository) SetAnswer(status int) {
	r.hub.mu.Lock()
	defer r.hub.mu.Unlock()
	r.answer = status
}

// SetPushAnswer scripts the pushes to the repository: 0 takes them, and
// any other status answers every request of a push with it, while fetches
// are served.
func (r *Repository) SetPushAnswer(status int) {
	r.hub.mu.Lock()
	defer r.hub.mu.Unlock()
	r.pushAnswer = status
}

// Commits is the commits of the branch main, oldest first.
func (r *Repository) Commits(t testing.TB) []string {
	t.Helper()
	out, err := runGit(r.Dir(), nil, "", "rev-list", "--reverse", "HEAD")
	if err != nil {
		t.Fatalf("hubtest: %v", err)
	}
	return strings.Fields(out)
}

// Head is the tip of the branch main.
func (r *Repository) Head(t testing.TB) string {
	t.Helper()
	commits := r.Commits(t)
	return commits[len(commits)-1]
}

// AddCommit commits files, path to content, on top of main and returns the
// new commit; the files of the commit before stay.
func (r *Repository) AddCommit(t testing.TB, files map[string]string, message string) string {
	t.Helper()
	sha, err := commit(r.Dir(), files, message)
	if err != nil {
		t.Fatalf("hubtest: adding a commit: %v", err)
	}
	r.hub.moved(r.slug, "push", "")
	return sha
}

// AddCommitTo commits files on top of branch, or of main for a branch
// that does not exist yet, as a push from outside nightshift would, and
// returns the new commit.
func (r *Repository) AddCommitTo(t testing.TB, branch string, files map[string]string, message string) string {
	t.Helper()
	sha, err := commitTo(r.Dir(), "refs/heads/"+branch, files, message)
	if err != nil {
		t.Fatalf("hubtest: adding a commit to %s: %v", branch, err)
	}
	r.hub.moved(r.slug, "push", "")
	return sha
}

// BranchHead is the tip of branch, or empty when it does not exist.
func (r *Repository) BranchHead(t testing.TB, branch string) string {
	t.Helper()
	sha, err := resolveRef(r.Dir(), "refs/heads/"+branch)
	if err != nil {
		return ""
	}
	return sha
}

// Fetch is one git fetch or clone as the hub saw it: a run of consecutive
// requests to one repository's git endpoint, since a fetch over smart
// HTTP is several requests.
type Fetch struct {
	// Repository is the repository's path, /git/<org>/<slug>.git.
	Repository string
	Requests   []Request
}

// Fetches is every fetch the hub saw, in order. Requests to another route
// or another repository end a run.
func (h *Hub) Fetches() []Fetch {
	var out []Fetch
	last := ""
	for _, req := range h.Requests() {
		repo := repositoryOf(req.Path)
		if repo == "" {
			last = ""
			continue
		}
		if repo != last {
			out = append(out, Fetch{Repository: repo})
			last = repo
		}
		out[len(out)-1].Requests = append(out[len(out)-1].Requests, req)
	}
	return out
}

// repositoryOf is the /git/<org>/<slug>.git prefix of a path, or empty.
func repositoryOf(path string) string {
	rest, ok := strings.CutPrefix(path, "/git/")
	if !ok {
		return ""
	}
	parts := strings.SplitN(rest, "/", 3)
	if len(parts) < 2 || !strings.HasSuffix(parts[1], ".git") {
		return ""
	}
	return "/git/" + parts[0] + "/" + parts[1]
}

// gitEndpoint serves a repository as Parley does: the credential is the
// Basic password, and it must be a known, unrevoked token holding git:read
// or git:write.
func (h *Hub) gitEndpoint(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	repo := h.repos[repositoryOf(r.URL.Path)]
	var answer, refused int
	if repo != nil {
		answer, refused = repo.answer, repo.pushAnswer
	}
	quit := h.quit
	h.mu.Unlock()

	if answer == Hang {
		select {
		case <-r.Context().Done():
		case <-quit:
		}
		return
	}
	if answer != 0 {
		h.fail(w, r, answer, "scripted", "a scripted answer of the git endpoint")
		return
	}

	_, pat, _ := r.BasicAuth()
	h.mu.Lock()
	tok, known := h.tokens[pat]
	var copied Token
	if known {
		copied = *tok
	}
	h.mu.Unlock()
	if !known || copied.Revoked ||
		(!slices.Contains(copied.Permissions, "git:read") && !slices.Contains(copied.Permissions, "git:write")) {
		w.Header().Set("WWW-Authenticate", `Basic realm="Parley"`)
		h.fail(w, r, http.StatusUnauthorized, "unauthenticated", "missing, unknown or revoked credential, or no git:read")
		return
	}
	// A bound token reaches its own workspace's repository alone.
	if repo == nil || (copied.Workspace != "" && copied.Workspace != repo.slug) {
		h.fail(w, r, http.StatusNotFound, "not_found", "no such repository")
		return
	}
	push := strings.HasSuffix(r.URL.Path, "/git-receive-pack") || r.URL.Query().Get("service") == "git-receive-pack"
	if push && refused != 0 {
		h.fail(w, r, refused, "scripted", "a scripted answer to a push")
		return
	}
	if push && !slices.Contains(copied.Permissions, "git:write") {
		h.fail(w, r, http.StatusForbidden, "insufficient_scope", "a push needs git:write")
		return
	}
	if push && r.Method == http.MethodPost {
		if !h.recordPush(w, r, repo, pat) {
			return
		}
	}
	repo.backend.ServeHTTP(&noting{ResponseWriter: w, hub: h, r: r}, r)
	if push && r.Method == http.MethodPost {
		h.moved(repo.slug, "push", pat)
	}
}

// Push is one git push the hub received.
type Push struct {
	// Repository is the repository's path, /git/<org>/<slug>.git.
	Repository string
	// Credential is the HTTP Basic password the push was sent with.
	Credential string
	// Refs are the refs it updates, and Options its push options
	// (git push -o), in the order sent.
	Refs, Options []string
}

// Pushes is every push the hub received, in order.
func (h *Hub) Pushes() []Push {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.pushes)
}

// recordPush reads the commands and push options of a receive-pack
// request, records them and gives the body back to the request for git
// http-backend. A body it cannot read is answered 400.
func (h *Hub) recordPush(w http.ResponseWriter, r *http.Request, repo *Repository, credential string) bool {
	body, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "reading the push: "+err.Error())
		return false
	}
	// The body goes on with its length, so that git http-backend gets a
	// CONTENT_LENGTH rather than a chunked body.
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.TransferEncoding = nil
	plain := body
	if r.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err == nil {
			plain, _ = io.ReadAll(zr)
		}
	}
	refs, options := parsePush(plain)
	h.mu.Lock()
	h.pushes = append(h.pushes, Push{Repository: repo.Path(), Credential: credential, Refs: refs, Options: options})
	h.mu.Unlock()
	return true
}

// parsePush reads the pkt-lines of a receive-pack request: the commands
// "<old> <new> <ref>" up to a flush, the first carrying the capabilities
// after a NUL, then the push options up to a flush when the capabilities
// name push-options.
func parsePush(body []byte) (refs, options []string) {
	next := func() (string, bool) {
		if len(body) < 4 {
			return "", false
		}
		n, err := strconv.ParseUint(string(body[:4]), 16, 16)
		if err != nil {
			return "", false
		}
		if n == 0 {
			body = body[4:]
			return "", false
		}
		if int(n) > len(body) || n < 4 {
			body = nil
			return "", false
		}
		line := strings.TrimSuffix(string(body[4:n]), "\n")
		body = body[n:]
		return line, true
	}
	withOptions := false
	for {
		line, ok := next()
		if !ok {
			break
		}
		cmd, caps, found := strings.Cut(line, "\x00")
		if found && slices.Contains(strings.Fields(caps), "push-options") {
			withOptions = true
		}
		if f := strings.Fields(cmd); len(f) == 3 {
			refs = append(refs, f[2])
		}
	}
	if withOptions {
		for {
			line, ok := next()
			if !ok {
				break
			}
			options = append(options, line)
		}
	}
	return refs, options
}

// noting notes the status git http-backend answers in the request log
// before it reaches the client.
type noting struct {
	http.ResponseWriter
	hub   *Hub
	r     *http.Request
	wrote bool
}

func (n *noting) WriteHeader(status int) {
	if !n.wrote {
		n.wrote = true
		n.hub.note(n.r, status, "")
	}
	n.ResponseWriter.WriteHeader(status)
}

func (n *noting) Write(b []byte) (int, error) {
	if !n.wrote {
		n.WriteHeader(http.StatusOK)
	}
	return n.ResponseWriter.Write(b)
}

func (n *noting) Flush() {
	if f, ok := n.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// The fixture is built once per test process and kept in memory, so that
// nothing of it outlives the process; each repository is a copy.
var fixture struct {
	once  sync.Once
	files []fixtureFile
	err   error
}

type fixtureFile struct {
	path string
	dir  bool
	mode fs.FileMode
	data []byte
}

// isolatedGitEnv keeps the user's and the system's git configuration, and
// the time, out of the fixture, so that its commits are the same in every
// run.
var isolatedGitEnv = []string{
	"GIT_CONFIG_NOSYSTEM=1",
	"GIT_CONFIG_GLOBAL=" + os.DevNull,
	"GIT_AUTHOR_NAME=" + fixtureName, "GIT_AUTHOR_EMAIL=" + fixtureEmail,
	"GIT_COMMITTER_NAME=" + fixtureName, "GIT_COMMITTER_EMAIL=" + fixtureEmail,
	"GIT_AUTHOR_DATE=" + fixtureTime.Format(time.RFC3339), "GIT_COMMITTER_DATE=" + fixtureTime.Format(time.RFC3339),
}

// fixtureName, fixtureEmail and fixtureTime are who makes the fixture's
// commits, and when.
const (
	fixtureName  = "hubtest"
	fixtureEmail = "hubtest@example.com"
)

var fixtureTime = time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)

func buildFixture() ([]fixtureFile, error) {
	scratch, err := os.MkdirTemp("", "hubtest-repo-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(scratch)
	dir := filepath.Join(scratch, "repo.git")
	if _, err := runGit(scratch, nil, "", "init", "-q", "--bare", "--template=", "--initial-branch=main", dir); err != nil {
		return nil, err
	}
	// Pushes are taken without a REMOTE_USER, and with their push options,
	// as Parley takes them. No git run in a repository starts its automatic
	// maintenance, which goes on in the background after the command and
	// writes in the repository while the hub copies it for a fork.
	for _, kv := range [][2]string{
		{"http.receivepack", "true"}, {"receive.advertisePushOptions", "true"},
		{"maintenance.auto", "false"}, {"gc.auto", "0"},
	} {
		if _, err := runGit(dir, nil, "", "config", kv[0], kv[1]); err != nil {
			return nil, err
		}
	}
	if _, err := commit(dir, map[string]string{
		"README.md":  "# demo\n\nThe fake hub's repository.\n",
		".gitignore": "*.log\n",
	}, "Start the demo"); err != nil {
		return nil, err
	}
	if _, err := commit(dir, map[string]string{
		"main.go": "package main\n\nfunc main() {}\n",
	}, "Add a program"); err != nil {
		return nil, err
	}
	var files []fixtureFile
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if d.IsDir() {
			files = append(files, fixtureFile{path: rel, dir: true})
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files = append(files, fixtureFile{path: rel, mode: info.Mode().Perm(), data: data})
		return nil
	})
	return files, err
}

// commit writes files on top of the bare repository's HEAD with git's
// plumbing, which needs no work tree.
func commit(gitDir string, files map[string]string, message string) (string, error) {
	return commitTo(gitDir, "HEAD", files, message)
}

// commitTo is commit on top of ref, or of HEAD for a ref that does not
// exist yet, moving ref to the new commit.
func commitTo(gitDir, ref string, files map[string]string, message string) (string, error) {
	if ref == "HEAD" {
		// The branch HEAD names is what a commit to HEAD moves.
		data, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
		if err != nil {
			return "", err
		}
		branch, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "ref: ")
		if !ok {
			return "", fmt.Errorf("HEAD of %s names no branch", gitDir)
		}
		ref = branch
	}
	parent, err := resolveRef(gitDir, ref)
	if err != nil {
		if parent, err = resolveRef(gitDir, "HEAD"); err != nil {
			parent = ""
		}
	}
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	// One git process writes the files, the tree and the commit and moves
	// the ref: a test's many commits would otherwise pay for a process
	// each. The commit is the one git commit-tree makes of the same tree
	// with the fixture's identity and time.
	var in strings.Builder
	fmt.Fprintf(&in, "commit %s\ncommitter %s <%s> %d +0000\ndata %d\n%s\n", ref, fixtureName, fixtureEmail, fixtureTime.Unix(), len(message)+1, message)
	if parent != "" {
		in.WriteString("from " + parent + "\n")
	}
	for _, path := range paths {
		fmt.Fprintf(&in, "M 100644 inline %s\ndata %d\n%s\n", path, len(files[path]), files[path])
	}
	if _, err := runGit(gitDir, nil, in.String(), "fast-import", "--quiet"); err != nil {
		return "", err
	}
	return resolveRef(gitDir, ref)
}

// resolveRef is the commit the ref of the repository in gitDir points at,
// HEAD followed to its branch; a ref the repository lacks is an error. A
// ref kept as a file of its own, as git writes one it updates, is read
// without starting git, which a test's many reads would otherwise pay
// for; any other is asked of git.
func resolveRef(gitDir, ref string) (string, error) {
	for range 5 {
		data, err := os.ReadFile(filepath.Join(gitDir, filepath.FromSlash(ref)))
		if err != nil {
			break
		}
		value := strings.TrimSpace(string(data))
		target, symbolic := strings.CutPrefix(value, "ref: ")
		if !symbolic {
			if len(value) < 40 {
				break
			}
			return value, nil
		}
		ref = target
	}
	return runGit(gitDir, nil, "", "rev-parse", "-q", "--verify", ref+"^{commit}")
}

func runGit(dir string, env []string, stdin string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), isolatedGitEnv...), env...)
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}
