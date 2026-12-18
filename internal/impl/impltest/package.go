// Package impltest holds what the tests of the implementation, of the
// review and of the daemon share: fixture packages built through afspec, a
// stub scheduler whose sessions a test scripts, and a workspace source.
package impltest

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/agent-fox-dev/spec/afspec"

	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// Registered is a workspace source holding the slugs it lists.
type Registered []string

// Get is the workspace slug, or workspace.ErrNotFound.
func (r Registered) Get(_ context.Context, slug string) (workspace.Workspace, error) {
	if !slices.Contains(r, slug) {
		return workspace.Workspace{}, fmt.Errorf("workspace %s: %w", slug, workspace.ErrNotFound)
	}
	return workspace.Workspace{Slug: slug}, nil
}

// List is every workspace r holds.
func (r Registered) List(context.Context) ([]workspace.Workspace, error) {
	out := make([]workspace.Workspace, len(r))
	for i, slug := range r {
		out[i] = workspace.Workspace{Slug: slug}
	}
	return out, nil
}

// Object is the workspace's object as the API answers it: its slug.
func (r Registered) Object(w workspace.Workspace) map[string]any {
	return map[string]any{"slug": w.Slug}
}

// Package is a fixture package, built through afspec: a full package that
// validates, with one task, active unless sealed. Its fields are strings
// so that a Package is the key its files are kept under.
type Package struct {
	ID, Name string
	// Intent is the intent of its PRD, "Greet the person." for none.
	Intent string
	// Deps are the packages its tasks.json names as dependencies, in order,
	// separated by spaces.
	Deps string
	// Paths are what its task touches, in order, separated by spaces,
	// greet.go for none.
	Paths string
	// Done has every task done; Claimed has its task in progress; Sealed
	// seals the package with its task open.
	Done, Claimed, Sealed bool
}

// Needing is the package with the dependencies ids, in that order.
func (p Package) Needing(ids ...string) Package {
	p.Deps = strings.Join(ids, " ")
	return p
}

// Touching is the package whose task touches paths, in that order.
func (p Package) Touching(paths ...string) Package {
	p.Paths = strings.Join(paths, " ")
	return p
}

// Finished is the package with every task done.
func (p Package) Finished() Package {
	p.Done = true
	return p
}

// Begun is the package with its task in progress.
func (p Package) Begun() Package {
	p.Claimed = true
	return p
}

// Dir is the package's directory in a repository.
func (p Package) Dir() string { return ".specs/" + p.ID + "_" + p.Name }

// built holds the files of each package asked for, built once per test
// process.
var built sync.Map

// Build is the files of a tree whose .specs holds the package, by
// slash-separated path. The package is built once per test process, and
// the map is the caller's own.
func (p Package) Build() (map[string]string, error) {
	build, _ := built.LoadOrStore(p, sync.OnceValues(p.build))
	files, err := build.(func() (map[string]string, error))()
	return maps.Clone(files), err
}

// Files is what Build gives, and fails the test when the package cannot
// be built.
func (p Package) Files(t testing.TB) map[string]string {
	t.Helper()
	files, err := p.Build()
	if err != nil {
		t.Fatalf("building the package %s: %v", p.Dir(), err)
	}
	return files
}

// Tree is the files of the packages together, as one commit holds them.
func Tree(t testing.TB, pkgs ...Package) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, p := range pkgs {
		maps.Copy(files, p.Files(t))
	}
	return files
}

// WriteFiles writes files, by slash-separated path, under dir.
func WriteFiles(dir string, files map[string]string) error {
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// WriteTree writes files, by slash-separated path, into a directory of the
// test's own and returns it.
func WriteTree(t testing.TB, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if err := WriteFiles(dir, files); err != nil {
		t.Fatal(err)
	}
	return dir
}

// build saves the package through afspec and reads the tree it wrote.
func (p Package) build() (map[string]string, error) {
	root, err := os.MkdirTemp("", "impltest-package-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)
	dir := filepath.Join(root, filepath.FromSlash(p.Dir()))
	intent := p.Intent
	if intent == "" {
		intent = "Greet the person."
	}
	spec := afspec.CreateSpec(p.ID, p.Name)
	spec.Title, spec.CreatedAt, spec.Source = "Greeting", "2026-11-28T00:00:00Z", "docs/prd/greeting.md"
	spec.PRDBody = "# Greeting\n\n## Intent\n\n" + intent + "\n\n## Goals\n\n- Say hello.\n\n## Non-goals\n\n- Say more.\n"
	rationale := "a person likes to be greeted"
	req, err := afspec.AddRequirement(*spec.Requirements, afspec.Requirement{Id: "REQ-1", Title: "Greeting", Rationale: &rationale,
		Criteria: []afspec.Criterion{afspec.EventDrivenCriterion("REQ-1.1", "a person asks", "greeter", "say hello").
			WithContract("the text hello").WithCheck(afspec.CheckKindUnit, nil, "assert greet() == 'hello'")}})
	if err != nil {
		return nil, err
	}
	req, err = afspec.AddExecutionPath(req, afspec.ExecutionPath{Id: "PATH-1", Title: "A greeting",
		Steps: []afspec.PathStep{{Actor: "person", Action: "asks"}, {Actor: "greeter", Action: "says hello"}},
		Smoke: afspec.Smoke{RealComponents: []string{"greeter"}, EndState: []string{"hello is printed"}}})
	if err != nil {
		return nil, err
	}
	touches := []string{"greet.go"}
	if p.Paths != "" {
		touches = strings.Fields(p.Paths)
	}
	tasks, err := afspec.AddTask(*spec.Tasks, afspec.Task{Id: 1, Title: "Greet", Criteria: []string{"REQ-1"},
		Steps: []string{"write greet"}, Touches: touches})
	if err != nil {
		return nil, err
	}
	tasks.TestCommands = afspec.TestCommands{AllTests: "go test ./...", Linter: "go vet ./..."}
	for _, id := range strings.Fields(p.Deps) {
		tasks = afspec.AddDependency(tasks, afspec.Dependency{Spec: id, Reason: "builds on it"})
	}
	spec.Requirements, spec.Tasks = &req, &tasks
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := spec.Save(dir); err != nil {
		return nil, err
	}
	active, err := spec.Transition("active", dir)
	if err != nil {
		return nil, err
	}
	if p.Done {
		// The task and the integration task a full package has after it.
		active.Progress = active.CompleteTaskStates([]int{1, 2})
		if err := active.SaveProgress(dir); err != nil {
			return nil, err
		}
	}
	if p.Claimed {
		if active.Progress, err = active.TransitionTask(1, "in_progress"); err != nil {
			return nil, err
		}
		if err := active.SaveProgress(dir); err != nil {
			return nil, err
		}
	}
	if p.Sealed {
		if _, err := active.Transition("sealed", dir); err != nil {
			return nil, err
		}
	}
	files := map[string]string{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		files[filepath.ToSlash(rel)] = string(content)
		return err
	})
	return files, err
}
