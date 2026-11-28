package plan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/gitclone"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/spec/afspec"
)

// outcomeWritten is the outcome of a planner that wrote and pushed its
// package.
const outcomeWritten = "written"

// result is what the acceptance reads of a planner's result file.
type result struct {
	Outcome         string  `json:"outcome"`
	Reason          string  `json:"reason"`
	RemainingScopes []scope `json:"remaining_scopes"`
	Replies         []reply `json:"replies"`
}

// reply is the planner's answer to the finding ID of its findings file:
// whether it changed the package for it, and what it says.
type reply struct {
	ID     string `json:"id"`
	Action string `json:"action"`
	Text   string `json:"text"`
}

// scope is a part of the work the planner left out of its package.
type scope struct {
	Name    string `json:"name"`
	Summary string `json:"summary"`
	Text    string `json:"text"`
}

// accepted is a package the acceptance took from an item's fork, with the
// parts its planner left out of it and, from a revision, its replies to
// the findings.
type accepted struct {
	pkg     Package
	scopes  []scope
	replies []reply
}

// refusal is why a planner's result, or what the item's branch holds, is
// not accepted. Its text is the reason a refused session fails with.
type refusal struct{ reason string }

func (r *refusal) Error() string { return r.reason }

func refuse(format string, args ...any) error {
	return &refusal{reason: fmt.Sprintf(format, args...)}
}

// accept is the acceptance of the planner's result res for it, whose
// package number is number: the result says written, and the fork holds
// the package asked for. A plan counts by what the hub holds, not by the
// session's account of it. What is not accepted is a refusal; any other
// error is of the read itself.
func (s *Service) accept(ctx context.Context, it item.Item, number string, res session.RunResult) (*accepted, error) {
	var doc result
	// A document that is no result has no outcome either.
	if len(res.ResultFile) > 0 && json.Unmarshal(res.ResultFile, &doc) != nil {
		doc = result{}
	}
	switch {
	case doc.Outcome == "":
		return nil, refuse("planner: result has no outcome")
	case doc.Outcome != outcomeWritten && doc.Reason == "":
		return nil, refuse("planner: %s", doc.Outcome)
	case doc.Outcome != outcomeWritten:
		return nil, refuse("planner: %s: %s", doc.Outcome, doc.Reason)
	}
	got, err := s.onFork(ctx, it, number)
	if err != nil {
		return nil, err
	}
	got.scopes, got.replies = doc.RemainingScopes, doc.Replies
	return got, nil
}

// onFork reads the package with the number number at the head of the
// item's branch on its fork: the branch is there, one directory under
// .specs has the number as its prefix, compared as a number, and the
// package in it loads and validates with no error; warnings do not count.
// It is read in nightshift's own clone of the fork, brought to the head
// with a token minted for that one fetch, never the worker token (ADR
// 05), and never in the session's clone, which holds what a session left
// behind. What is missing is a refusal.
func (s *Service) onFork(ctx context.Context, it item.Item, number string) (*accepted, error) {
	rec, err := s.changes.Get(ctx, it.Number)
	if err != nil {
		return nil, err
	}
	head, err := s.changes.Head(ctx, it.Number)
	if errors.Is(err, change.ErrNoBranch) {
		return nil, refuse("branch %s is not on the fork", rec.Branch)
	}
	if err != nil {
		return nil, err
	}
	clone := s.cloneDir(rec.Fork)
	err = s.hub.WithFetchToken(ctx, rec.Fork, func(token string) error {
		return gitclone.Sync(ctx, gitclone.Options{URL: rec.GitURL, Token: token, Dir: clone, Commit: head, Runner: s.runner})
	})
	if err != nil {
		return nil, fmt.Errorf("cannot fetch %s of %s: %w", rec.Branch, rec.Fork, err)
	}
	specs := filepath.Join(clone, afspec.DefaultSpecDirName)
	name, err := packageName(specs, number)
	if err != nil {
		return nil, err
	}
	if name == "" {
		return nil, refuse("no package %s on the branch", number)
	}
	dir := filepath.Join(specs, name)
	spec, err := afspec.LoadSpec(dir)
	if err != nil {
		return nil, refuse("package %s does not load: %v", number, err)
	}
	verdict, err := afspec.ValidateInRoot(specs, spec)
	if err != nil {
		return nil, fmt.Errorf("validating the package %s of %s: %w", number, rec.Fork, err)
	}
	if len(verdict.Errors) > 0 {
		first := verdict.Errors[0]
		return nil, refuse("package %s does not validate: %s: %s", number, first.Check, first.Message)
	}
	files, err := readFiles(dir)
	if err != nil {
		return nil, fmt.Errorf("reading the package %s of %s: %w", number, rec.Fork, err)
	}
	return &accepted{pkg: Package{Number: number, Dir: afspec.DefaultSpecDirName + "/" + name, Head: head, Files: files}}, nil
}

// packageName is the name of the directory under specs whose numeric
// prefix equals number as a number, so that 7 names 07_x; empty when
// there is none, as when specs does not exist.
func packageName(specs, number string) (string, error) {
	want, err := strconv.Atoi(number)
	if err != nil {
		return "", fmt.Errorf("the package number %q: %w", number, err)
	}
	if _, err := os.Stat(specs); errors.Is(err, fs.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	names, err := afspec.ListSpecDirs(specs)
	if err != nil {
		return "", err
	}
	for _, name := range names {
		prefix, _, err := afspec.ParseSpecDirName(name)
		if err != nil {
			continue
		}
		if n, err := strconv.Atoi(prefix); err == nil && n == want {
			return name, nil
		}
	}
	return "", nil
}

// readFiles is every regular file under dir, by its slash-separated path
// below dir.
func readFiles(dir string) (map[string][]byte, error) {
	files := map[string][]byte{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = content
		return nil
	})
	return files, err
}
