package plan_test

import (
	"bytes"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/spec/afspec"
)

// forkGit runs git in the hub's repository of item n's fork and returns
// its trimmed output.
func (f *fixture) forkGit(t *testing.T, n int64, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = f.hub.Repository("acme", forkOf(n)).Dir()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in the fork of item %d: %v: %s", strings.Join(args, " "), n, err, out)
	}
	return strings.TrimSpace(string(out))
}

// packageAt is the package 05_greeting as the hub's repository of item
// n's fork holds it at commit.
func (f *fixture) packageAt(t *testing.T, n int64, commit string) *afspec.Spec {
	t.Helper()
	files := map[string]string{}
	for _, name := range strings.Fields(f.forkGit(t, n, "ls-tree", "-r", "--name-only", commit, greetingDir)) {
		cmd := exec.Command("git", "show", commit+":"+name)
		cmd.Dir = f.hub.Repository("acme", forkOf(n)).Dir()
		content, err := cmd.Output()
		if err != nil {
			t.Fatalf("reading %s at %s: %v", name, commit, err)
		}
		files[name] = string(content)
	}
	spec, err := afspec.LoadSpec(writeUnder(t, files, greetingDir))
	if err != nil {
		t.Fatalf("loading the package at %s: %v", commit, err)
	}
	return spec
}

// approve answers the open plan decision of item n with approve and has
// the answer stored.
func (f *fixture) approve(t *testing.T, n int64) {
	t.Helper()
	f.answer(t, f.asked(t, n), "approve", "")
}

func TestStepAwaiting_ActivatesAnApprovedPackageOnTheItemsBranchOnce(t *testing.T) {
	t.Parallel()
	runner, ran := recordingRunner(t)
	f := newFixture(t, activating(t, runner))
	it, accepted := f.awaiting(t, pkgGreeting)
	n := it.Number
	f.approve(t, n)

	if err := f.await(t, n); err != nil {
		t.Fatalf("StepAwaiting = %v, want nil", err)
	}

	head := f.hub.Ref(forkOf(n), branchOf(n))
	if head == accepted || f.forkGit(t, n, "rev-parse", head+"^") != accepted {
		t.Fatalf("the item's branch is at %s, want one commit on top of the accepted %s", head, accepted)
	}
	if got := f.forkGit(t, n, "log", "-1", "--format=%s|%an <%ae>|%cn <%ce>", head); got != "chore: activate package 05_greeting|nightshift <nightshift@localhost>|nightshift <nightshift@localhost>" {
		t.Errorf("the commit's subject, author and committer are %q, want the activation by nightshift", got)
	}
	for _, name := range strings.Fields(f.forkGit(t, n, "diff", "--name-only", accepted, head)) {
		if !strings.HasPrefix(name, greetingDir+"/") {
			t.Errorf("the commit changes %s, want files of the package's directory alone", name)
		}
	}
	if spec := f.packageAt(t, n, head); spec.Status != "active" || spec.IntentHash == nil {
		t.Errorf("the package at the branch's head has the status %q and the intent hash %v, want it active with one", spec.Status, spec.IntentHash)
	}
	if got := f.get(t, n); got.State != item.StateReady || got.WaitingOn != nil {
		t.Errorf("the item is %s and waits on %+v, want ready with no open decision", got.State, got.WaitingOn)
	}
	if _, text := f.lastEntry(t, n); text != "awaiting_approval -> ready: plan approved" {
		t.Errorf("the item's last entry is %q, want its move to ready because the plan was approved", text)
	}
	if got := f.entries(t, n, "plan_approved"); !slices.Equal(got, []string{"package 05_greeting activated"}) {
		t.Errorf("the entries plan_approved are %q, want the one of the activated package", got)
	}

	// git never has the worker token: not in a command line, not in a
	// process's environment, not in a file of the clone, and the push bears
	// a token of its own that is dead afterwards.
	activated := false
	for _, p := range ran() {
		activated = activated || strings.Contains(p.line, " activate-package '"+greetingDir+"'")
		if strings.Contains(p.line, f.worker) || slices.ContainsFunc(p.env, func(v string) bool { return strings.Contains(v, f.worker) }) {
			t.Errorf("the process %q was given the worker token", p.line)
		}
	}
	if !activated {
		t.Error("no process the runner started was the activation of the package's directory")
	}
	err := filepath.WalkDir(f.cloneOf(n), func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		content, err := os.ReadFile(path)
		if err == nil && bytes.Contains(content, []byte(f.worker)) {
			t.Errorf("the clone's file %s holds the worker token", path)
		}
		return err
	})
	if err != nil {
		t.Fatalf("reading the clone: %v", err)
	}
	pushes := f.hub.Pushes()
	if len(pushes) != 1 || pushes[0].Repository != "/git/acme/"+forkOf(n)+".git" || !slices.Equal(pushes[0].Refs, []string{"refs/heads/" + branchOf(n)}) {
		t.Fatalf("the hub received the pushes %+v, want one of the item's branch to its fork", pushes)
	}
	var pushed *hubtest.Token
	for _, tok := range f.hub.MintedTokens() {
		if !tok.Revoked {
			t.Errorf("the token %+v is still valid, want every token of a fetch or a push revoked", tok)
		}
		if tok.PAT() == pushes[0].Credential {
			pushed = &tok
		}
	}
	if pushes[0].Credential == f.worker || pushed == nil || pushed.Workspace != forkOf(n) ||
		!slices.Equal(pushed.Permissions, []string{"git:write"}) || pushed.Expires != 30 {
		t.Errorf("the push bore the token %+v, want one minted for it: bound to the fork, git:write alone, 30 days", pushed)
	}

	// The answer carried out again, for a package that is active already,
	// activates, commits and pushes nothing.
	f.walk(t, n, item.StateImplementing, item.StateReviewing, item.StateLanding, item.StateVerifying, item.StateAwaitingApproval)
	f.approve(t, n)
	if err := f.await(t, n); err != nil {
		t.Fatalf("StepAwaiting for the package that is active already = %v, want nil", err)
	}
	if got := f.hub.Ref(forkOf(n), branchOf(n)); got != head {
		t.Errorf("the item's branch is at %s after the second approval, want it left at %s", got, head)
	}
	if got := f.entries(t, n, "plan_approved"); len(got) != 1 {
		t.Errorf("the thread holds the entries plan_approved %q, want one", got)
	}
	if got := f.get(t, n); got.State != item.StateReady {
		t.Errorf("the item is %s after the second approval, want ready", got.State)
	}
	if got := len(f.hub.Pushes()); got != 1 {
		t.Errorf("the hub received %d pushes, want the one of the activation", got)
	}
}

func TestStepAwaiting_AsksAgainWhenThePackageCannotBeActivated(t *testing.T) {
	t.Parallel()
	f := newFixture(t, activating(t, &command.Runner{}))
	// A package without an intent validates and is accepted; it cannot be
	// activated.
	it, accepted := f.awaiting(t, pkgNoIntent)
	n := it.Number
	first := f.asked(t, n)
	f.answer(t, first, "approve", "")

	if err := f.await(t, n); err != nil {
		t.Fatalf("StepAwaiting = %v, want nil", err)
	}

	if got := f.get(t, n); got.State != item.StateAwaitingApproval {
		t.Errorf("the item is %s, want awaiting_approval", got.State)
	}
	ds := f.open(t, n)
	if len(ds) != 1 || ds[0].ID == first.ID {
		t.Fatalf("the item has the open decisions %+v, want one that is not the answered %d", ds, first.ID)
	}
	second := ds[0]
	last := second.Evidence[len(second.Evidence)-1]
	if last.Label != "activation failed" || !strings.HasPrefix(last.Text, "activate-package: ") {
		t.Errorf("the new decision's last evidence is %+v, want activation failed with the command's output", last)
	}
	var labels, before []string
	for _, e := range second.Evidence[:len(second.Evidence)-1] {
		labels = append(labels, e.Label)
	}
	for _, e := range first.Evidence {
		before = append(before, e.Label)
	}
	if !slices.Equal(labels, before) {
		t.Errorf("the new decision's evidence before the failure is labelled %q, want the first decision's %q", labels, before)
	}
	if second.Recommended != "revise" {
		t.Errorf("the new decision recommends %q, want revise", second.Recommended)
	}
	failed := f.entries(t, n, "activation_failed")
	if len(failed) != 1 || !strings.HasPrefix(failed[0], "activate-package: ") {
		t.Errorf("the entries activation_failed are %q, want one with the first line of the command's output", failed)
	}
	if got := f.hub.Ref(forkOf(n), branchOf(n)); got != accepted {
		t.Errorf("the item's branch is at %s, want it left at the accepted %s", got, accepted)
	}
	if pushes := f.hub.Pushes(); len(pushes) != 0 {
		t.Errorf("the hub received the pushes %+v, want none", pushes)
	}
	if got := f.entries(t, n, "plan_approved"); len(got) != 0 {
		t.Errorf("the thread holds the entries plan_approved %q, want none", got)
	}
}

func TestStepAwaiting_CarriesTheApprovalOutAgainWhenThePushWasRefused(t *testing.T) {
	t.Parallel()
	f := newFixture(t, activating(t, &command.Runner{}))
	it, accepted := f.awaiting(t, pkgGreeting)
	n := it.Number
	f.approve(t, n)
	repo := f.hub.Repository("acme", forkOf(n))
	repo.SetPushAnswer(http.StatusForbidden)

	err := f.await(t, n)

	if err == nil {
		t.Fatal("StepAwaiting = nil while the hub refuses the push, want an error")
	}
	for _, tok := range f.hub.MintedTokens() {
		if strings.Contains(err.Error(), tok.PAT()) || strings.Contains(err.Error(), tok.Secret) {
			t.Errorf("the error %q holds a token", err)
		}
		if !tok.Revoked {
			t.Errorf("the token %+v is still valid after the refused push, want it revoked", tok)
		}
	}
	if got := f.get(t, n); got.State != item.StateAwaitingApproval {
		t.Errorf("the item is %s, want awaiting_approval", got.State)
	}
	if ds := f.open(t, n); len(ds) != 0 {
		t.Errorf("the item has %d open decisions, want none: the answer is carried out again", len(ds))
	}
	if p := f.stored(t, n); p.Answer == nil || p.Answer.Option != "approve" {
		t.Errorf("the plan holds the answer %+v, want approve kept", p.Answer)
	}
	if got := f.hub.Ref(forkOf(n), branchOf(n)); got != accepted {
		t.Errorf("the item's branch is at %s, want it left at the accepted %s", got, accepted)
	}
	if got := append(f.entries(t, n, "plan_approved"), f.entries(t, n, "activation_failed")...); len(got) != 0 {
		t.Errorf("the thread holds %q, want no entry of an approval or a failed activation", got)
	}

	repo.SetPushAnswer(0)
	if err := f.await(t, n); err != nil {
		t.Fatalf("StepAwaiting once the hub takes the push = %v, want nil", err)
	}
	if got := f.get(t, n); got.State != item.StateReady {
		t.Errorf("the item is %s, want ready", got.State)
	}
	head := f.hub.Ref(forkOf(n), branchOf(n))
	if head == accepted || f.forkGit(t, n, "rev-parse", head+"^") != accepted {
		t.Errorf("the item's branch is at %s, want one commit on top of the accepted %s", head, accepted)
	}
}

func TestActivateMain_ActivatesTheDraftPackageOfADirectory(t *testing.T) {
	t.Parallel()
	dir := writeUnder(t, plannerPackage(t, pkgGreeting), greetingDir)
	var stderr bytes.Buffer

	code := plan.ActivateMain([]string{dir}, &stderr)

	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("ActivateMain = %d with %q on stderr, want 0 and nothing", code, stderr.String())
	}
	spec, err := afspec.LoadSpec(dir)
	if err != nil {
		t.Fatalf("loading the activated package: %v", err)
	}
	if spec.Status != "active" || spec.IntentHash == nil {
		t.Errorf("the package has the status %q and the intent hash %v, want it active with one", spec.Status, spec.IntentHash)
	}
}

func TestActivateMain_RefusesWhatItCannotActivateAndChangesNoFile(t *testing.T) {
	t.Parallel()
	const usage = "usage: nightshiftd activate-package <directory>\n"
	active := func(t *testing.T) string {
		files, err := packageFiles()
		if err != nil {
			t.Fatal(err)
		}
		return writeUnder(t, files, ".specs/04_greeting")
	}
	for _, r := range []struct {
		name string
		// dir makes the directory, empty for a call that names none.
		dir      func(t *testing.T) string
		args     func(dir string) []string
		wantCode int
	}{
		{name: "an empty directory", dir: func(t *testing.T) string { return t.TempDir() }, wantCode: 1},
		{name: "a package that is active already", dir: active, wantCode: 1},
		{name: "a draft without an intent", wantCode: 1,
			dir: func(t *testing.T) string { return writeUnder(t, plannerPackage(t, pkgNoIntent), greetingDir) }},
		{name: "no directory", args: func(string) []string { return nil }, wantCode: 2},
		{name: "two arguments", wantCode: 2, args: func(dir string) []string { return []string{dir, "x"} },
			dir: func(t *testing.T) string { return writeUnder(t, plannerPackage(t, pkgGreeting), greetingDir) }},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			dir := ""
			if r.dir != nil {
				dir = r.dir(t)
			}
			args := []string{dir}
			if r.args != nil {
				args = r.args(dir)
			}
			var before map[string]string
			if dir != "" {
				var err error
				if before, err = readTree(dir); err != nil {
					t.Fatal(err)
				}
			}
			var stderr bytes.Buffer

			code := plan.ActivateMain(args, &stderr)

			if code != r.wantCode {
				t.Errorf("ActivateMain = %d, want %d (stderr %q)", code, r.wantCode, stderr.String())
			}
			got := stderr.String()
			switch r.wantCode {
			case 1:
				if !strings.HasPrefix(got, "activate-package: ") || strings.Count(got, "\n") != 1 || !strings.HasSuffix(got, "\n") || got == "activate-package: \n" {
					t.Errorf("stderr = %q, want one line that starts with activate-package: and gives the error", got)
				}
			case 2:
				if got != usage {
					t.Errorf("stderr = %q, want %q", got, usage)
				}
			}
			if dir != "" {
				after, err := readTree(dir)
				if err != nil {
					t.Fatal(err)
				}
				if !maps.Equal(before, after) {
					t.Errorf("the files of the directory changed, want them byte for byte as before")
				}
			}
		})
	}
}
