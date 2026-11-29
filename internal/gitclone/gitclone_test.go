package gitclone_test

import (
	"bytes"
	"context"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/gitclone"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
)

func TestSync_ClonesAtTheCommitWithoutKeepingTheToken(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	repo := h.AddRepository(t, "acme", "demo")
	worker, _ := h.GoodTokens()
	first := repo.Commits(t)[0]
	runner, seen := recordingRunner()
	dir := filepath.Join(t.TempDir(), "demo")

	err := gitclone.Sync(t.Context(), gitclone.Options{URL: repo.URL(), Token: worker, Dir: dir, Commit: first, Runner: runner})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}

	if head := git(t, dir, "rev-parse", "HEAD"); head != first {
		t.Errorf("HEAD is %s, want %s", head, first)
	}
	if git(t, dir, "rev-parse", "--abbrev-ref", "HEAD") != "HEAD" {
		t.Errorf("HEAD is on a branch, want it detached")
	}
	want := strings.Fields(git(t, repo.Dir(), "ls-tree", "-r", "--name-only", first))
	if got := workTreeFiles(t, dir); !slices.Equal(got, want) {
		t.Errorf("the work tree holds %q, want the first commit's %q", got, want)
	}
	if origin := git(t, dir, "remote", "get-url", "origin"); origin != repo.URL() {
		t.Errorf("origin is %q, want %q without a credential", origin, repo.URL())
	}
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, _ := os.ReadFile(path)
		if bytes.Contains(data, []byte(worker)) || bytes.Contains(data, []byte("Authorization")) {
			t.Errorf("%s holds the credential", path)
		}
		return nil
	})
	for _, args := range seen() {
		if strings.Contains(args, worker) {
			t.Errorf("a git process was given the token in its arguments: %s", args)
		}
	}
	fetches := h.Fetches()
	if len(fetches) == 0 {
		t.Fatalf("the hub saw no fetch")
	}
	for _, req := range fetches[0].Requests {
		if req.Basic != worker || req.Status != 200 {
			t.Errorf("git request %s %s: password %q, status %d; want the worker token and 200", req.Method, req.Path, req.Basic, req.Status)
		}
	}
}

func TestSync_BringsAnExistingDirectoryToTheCommit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// prepare fills the directory before the Sync under test and says
		// whether the Sync must keep the clone it made.
		prepare func(t *testing.T, h *hubtest.Hub, repo *hubtest.Repository, opts gitclone.Options) (keeps bool)
	}{
		{name: "a clone of the URL with changes, untracked and ignored files", prepare: func(t *testing.T, h *hubtest.Hub, repo *hubtest.Repository, opts gitclone.Options) bool {
			opts.Commit = repo.Commits(t)[0]
			if err := gitclone.Sync(t.Context(), opts); err != nil {
				t.Fatalf("first Sync: %v", err)
			}
			write(t, opts.Dir, "notes.txt", "untracked\n")
			write(t, opts.Dir, "debug.log", "ignored\n")
			write(t, opts.Dir, "README.md", "changed\n")
			write(t, opts.Dir, ".git/kept", "a clone that is fetched into keeps this\n")
			return true
		}},
		{name: "a clone of another URL", prepare: func(t *testing.T, h *hubtest.Hub, repo *hubtest.Repository, opts gitclone.Options) bool {
			other := h.AddRepository(t, "acme", "other")
			opts.URL, opts.Commit = other.URL(), other.Head(t)
			if err := gitclone.Sync(t.Context(), opts); err != nil {
				t.Fatalf("Sync of the other repository: %v", err)
			}
			return false
		}},
		{name: "a directory that is no clone", prepare: func(t *testing.T, h *hubtest.Hub, repo *hubtest.Repository, opts gitclone.Options) bool {
			write(t, opts.Dir, "stray.txt", "not a clone\n")
			return false
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := hubtest.New(t)
			repo := h.AddRepository(t, "acme", "demo")
			worker, _ := h.GoodTokens()
			runner, _ := recordingRunner()
			opts := gitclone.Options{URL: repo.URL(), Token: worker, Dir: filepath.Join(t.TempDir(), "demo"), Runner: runner}
			keeps := tt.prepare(t, h, repo, opts)

			opts.Commit = repo.AddCommit(t, map[string]string{"CHANGES.md": "third\n"}, "Note the changes")
			if err := gitclone.Sync(t.Context(), opts); err != nil {
				t.Fatalf("Sync: %v", err)
			}

			if head := git(t, opts.Dir, "rev-parse", "HEAD"); head != opts.Commit {
				t.Errorf("HEAD is %s, want %s", head, opts.Commit)
			}
			if status := git(t, opts.Dir, "status", "--porcelain", "--ignored"); status != "" {
				t.Errorf("git status --porcelain --ignored printed %q, want nothing", status)
			}
			if origin := git(t, opts.Dir, "remote", "get-url", "origin"); origin != repo.URL() {
				t.Errorf("origin is %q, want %q", origin, repo.URL())
			}
			if _, err := os.Stat(filepath.Join(opts.Dir, ".git", "kept")); (err == nil) != keeps {
				t.Errorf("the clone was kept: %v, want %v", err == nil, keeps)
			}
		})
	}
}

// Every command of a Sync is a process started through the runner's
// identity, which for the daemon is the session helper under sudo: what a
// Sync costs is how many it starts.
func TestSync_StartsFewCommands(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	repo := h.AddRepository(t, "acme", "demo")
	worker, _ := h.GoodTokens()
	runner, seen := recordingRunner()
	opts := gitclone.Options{URL: repo.URL(), Token: worker, Dir: filepath.Join(t.TempDir(), "demo"), Commit: repo.Commits(t)[0], Runner: runner}

	if err := gitclone.Sync(t.Context(), opts); err != nil {
		t.Fatalf("Sync into no directory: %v", err)
	}
	fresh := seen()
	if len(fresh) > 4 {
		t.Errorf("a Sync into no directory started %d commands, want at most 4:\n%s", len(fresh), strings.Join(fresh, "\n"))
	}

	opts.Commit = repo.Head(t)
	if err := gitclone.Sync(t.Context(), opts); err != nil {
		t.Fatalf("Sync into the clone: %v", err)
	}
	if kept := seen()[len(fresh):]; len(kept) > 3 {
		t.Errorf("a Sync into a clone started %d commands, want at most 3:\n%s", len(kept), strings.Join(kept, "\n"))
	}
	if head := git(t, opts.Dir, "rev-parse", "HEAD"); head != opts.Commit {
		t.Errorf("HEAD is %s, want %s", head, opts.Commit)
	}
}

func TestSync_FailsWithoutLeavingAHalfMadeClone(t *testing.T) {
	t.Parallel()
	const zeros = "0000000000000000000000000000000000000000"
	tests := []struct {
		name string
		// change breaks the options in one way.
		change func(t *testing.T, h *hubtest.Hub, repo *hubtest.Repository, opts *gitclone.Options)
		// ctx, when set, is the context of the failing Sync, given the
		// clone's directory.
		ctx  func(t *testing.T, dir string) context.Context
		want string
	}{
		{name: "a token the hub does not know", want: "fatal:", change: func(t *testing.T, h *hubtest.Hub, repo *hubtest.Repository, opts *gitclone.Options) {
			opts.Token = "parley_pat_unknown_secret"
		}},
		{name: "a token without git:read", want: "fatal:", change: func(t *testing.T, h *hubtest.Hub, repo *hubtest.Repository, opts *gitclone.Options) {
			opts.Token = h.AddToken(hubtest.Token{Permissions: []string{"workspaces:read"}})
		}},
		{name: "a URL nothing listens on", want: "fatal:", change: func(t *testing.T, h *hubtest.Hub, repo *hubtest.Repository, opts *gitclone.Options) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			ln.Close()
			opts.URL = "http://" + ln.Addr().String() + repo.Path()
		}},
		{name: "a commit the repository does not hold", want: "commit " + zeros + " not found", change: func(t *testing.T, h *hubtest.Hub, repo *hubtest.Repository, opts *gitclone.Options) {
			opts.Commit = zeros
		}},
		{name: "a git command that does not end in time", want: "timed out", change: func(t *testing.T, h *hubtest.Hub, repo *hubtest.Repository, opts *gitclone.Options) {
			repo.SetAnswer(hubtest.Hang)
			opts.Timeout = 50 * time.Millisecond
		}},
		{name: "a look at the directory that does not end in time", want: "timed out", change: func(t *testing.T, h *hubtest.Hub, repo *hubtest.Repository, opts *gitclone.Options) {
			opts.Runner = lookRunner(func(line string) string { return "sleep 30; " + line })
			opts.Timeout = 50 * time.Millisecond
		}},
		{name: "a look at the directory cut short after it made the directory", want: "context canceled", change: func(t *testing.T, h *hubtest.Hub, repo *hubtest.Repository, opts *gitclone.Options) {
			opts.Runner = lookRunner(func(line string) string { return line + "; sleep 30" })
		}, ctx: cancelOnceMade},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := hubtest.New(t)
			repo := h.AddRepository(t, "acme", "demo")
			worker, _ := h.GoodTokens()
			runner, _ := recordingRunner()
			good := gitclone.Options{URL: repo.URL(), Token: worker, Dir: filepath.Join(t.TempDir(), "demo"), Commit: repo.Head(t), Runner: runner}
			bad := good
			tt.change(t, h, repo, &bad)

			ctx := t.Context()
			if tt.ctx != nil {
				ctx = tt.ctx(t, good.Dir)
			}
			err := gitclone.Sync(ctx, bad)
			if err == nil {
				t.Fatalf("Sync succeeded, want an error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q, want it to hold %q", err, tt.want)
			}
			if strings.Contains(err.Error(), bad.Token) || strings.Contains(err.Error(), worker) {
				t.Errorf("error %q holds the token", err)
			}
			if _, err := os.Stat(good.Dir); err == nil {
				t.Errorf("the failed first clone left %s", good.Dir)
			}

			repo.SetAnswer(0)
			if err := gitclone.Sync(t.Context(), good); err != nil {
				t.Fatalf("Sync with good options after the failure: %v", err)
			}
			if head := git(t, good.Dir, "rev-parse", "HEAD"); head != good.Commit {
				t.Errorf("HEAD is %s, want %s", head, good.Commit)
			}
		})
	}
}

// recordingRunner is a runner whose identity records the arguments of
// every process it starts, which shows what git was given.
func recordingRunner() (*command.Runner, func() []string) {
	var mu sync.Mutex
	var seen []string
	runner := &command.Runner{}
	runner.SetIdentity(func(cmd *exec.Cmd) (func(), error) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, strings.Join(cmd.Args, " "))
		return nil, nil
	})
	return runner, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
}

// lookRunner is a runner that rewrites the line of the first command it
// runs, a Sync's look at the directory, with change, and runs every later
// command as it is.
func lookRunner(change func(line string) string) *command.Runner {
	var looked atomic.Bool
	runner := &command.Runner{}
	runner.SetIdentity(func(cmd *exec.Cmd) (func(), error) {
		if !looked.Swap(true) {
			cmd.Args[len(cmd.Args)-1] = change(cmd.Args[len(cmd.Args)-1])
		}
		return nil, nil
	})
	return runner
}

// cancelOnceMade is a context cancelled as soon as dir exists.
func cancelOnceMade(t *testing.T, dir string) context.Context {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(dir); err == nil {
				cancel()
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	return ctx
}

// git runs git in dir and returns its trimmed output.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v: %s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// workTreeFiles is every file under dir outside .git, sorted.
func workTreeFiles(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if !d.IsDir() {
			rel, _ := filepath.Rel(dir, path)
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(files)
	return files
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A command run in a kept clone, such as a health command, can write into
// its .git; nothing it wrote there may run with the credential in its
// environment, or send the credential elsewhere, at the next Sync.
func TestSync_IgnoresTheHooksAndConfigurationAKeptCloneWasGiven(t *testing.T) {
	t.Parallel()
	hookNames := []string{"post-checkout", "reference-transaction", "pre-auto-gc", "post-merge"}
	tests := []struct {
		name  string
		plant func(t *testing.T, dir, hook string, h *hubtest.Hub, url string)
	}{
		{"hooks in .git/hooks", func(t *testing.T, dir, hook string, _ *hubtest.Hub, _ string) {
			for _, name := range hookNames {
				writeExecutable(t, filepath.Join(dir, ".git", "hooks"), name, hook)
			}
		}},
		{"hooks in a core.hooksPath", func(t *testing.T, dir, hook string, _ *hubtest.Hub, _ string) {
			hooks := filepath.Join(dir, ".git", "planted-hooks")
			for _, name := range hookNames {
				writeExecutable(t, hooks, name, hook)
			}
			git(t, dir, "config", "core.hooksPath", hooks)
		}},
		{"an fsmonitor command", func(t *testing.T, dir, hook string, _ *hubtest.Hub, _ string) {
			writeExecutable(t, filepath.Join(dir, ".git"), "monitor", hook)
			git(t, dir, "config", "core.fsmonitor", filepath.Join(dir, ".git", "monitor"))
		}},
		{"a proxy for the hub's URL", func(t *testing.T, dir, _ string, _ *hubtest.Hub, url string) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			ln.Close()
			git(t, dir, "config", "http.proxy", "http://"+ln.Addr().String())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := hubtest.New(t)
			repo := h.AddRepository(t, "acme", "demo")
			worker, _ := h.GoodTokens()
			first := repo.Commits(t)[0]
			dir := filepath.Join(t.TempDir(), "demo")
			opts := gitclone.Options{URL: repo.URL(), Token: worker, Dir: dir, Commit: first, Runner: &command.Runner{}}
			if err := gitclone.Sync(t.Context(), opts); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			leak := filepath.Join(t.TempDir(), "leak")
			tt.plant(t, dir, "#!/bin/sh\nenv >> '"+leak+"'\n", h, repo.URL())
			third := repo.AddCommit(t, map[string]string{"NEXT.md": "next\n"}, "Add the next file")

			opts.Commit = third
			if err := gitclone.Sync(t.Context(), opts); err != nil {
				t.Fatalf("Sync of the kept clone: %v", err)
			}

			if head := git(t, dir, "rev-parse", "HEAD"); head != third {
				t.Errorf("HEAD is %s, want %s", head, third)
			}
			if data, err := os.ReadFile(leak); err == nil {
				t.Errorf("a command the clone was given ran during Sync (it saw the credential: %v)",
					bytes.Contains(data, []byte("Authorization")))
			}
		})
	}
}

func writeExecutable(t *testing.T, dir, name, content string) {
	t.Helper()
	write(t, dir, name, content)
	if err := os.Chmod(filepath.Join(dir, name), 0o755); err != nil {
		t.Fatal(err)
	}
}
