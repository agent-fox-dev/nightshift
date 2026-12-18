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
	"time"

	"github.com/agent-fox-dev/spec/afspec"

	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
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

	// The daemon stops between the push of the activation and the item's
	// move, and carries the approval out again at its next start.
	moved := storetest.StopAt(t, f.store, "UPDATE OF state ON items", "NEW.state = 'ready'")
	if err := f.await(t, n); err == nil {
		t.Fatal("StepAwaiting = nil while the store refuses the item's move, want the store's error")
	}
	moved()
	head := f.hub.Ref(forkOf(n), branchOf(n))
	if head == accepted || f.forkGit(t, n, "rev-parse", head+"^") != accepted {
		t.Fatalf("the item's branch is at %s, want one commit on top of the accepted %s", head, accepted)
	}
	first := ran()
	if err := f.await(t, n); err != nil {
		t.Fatalf("StepAwaiting for the package that is active already = %v, want nil", err)
	}

	// Active already means that nothing is activated, committed or pushed
	// again.
	for _, p := range ran()[len(first):] {
		if strings.Contains(p.line, " activate-package ") || strings.Contains(p.line, "git commit") || strings.Contains(p.line, "git push") {
			t.Errorf("the approval carried out again started %q, want nothing activated, committed or pushed", p.line)
		}
	}
	if got := f.hub.Ref(forkOf(n), branchOf(n)); got != head {
		t.Errorf("the item's branch is at %s after the approval was carried out again, want it left at %s", got, head)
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
}

func TestStepAwaiting_ActivatesNothingOnABranchThatMovedSinceThePlanWasAccepted(t *testing.T) {
	t.Parallel()
	f := newFixture(t, activating(t, &command.Runner{}))
	it, accepted := f.awaiting(t, pkgGreeting)
	n := it.Number
	first := f.asked(t, n)
	// A revision that was not accepted left its push on the branch: what
	// the branch holds is not what the person reads.
	moved := f.push(t, n, plannerPackage(t, pkgRevised))
	f.answer(t, first, "approve", "")

	if err := f.await(t, n); err != nil {
		t.Fatalf("StepAwaiting = %v, want nil", err)
	}

	if got := f.get(t, n); got.State != item.StateAwaitingApproval {
		t.Fatalf("the item is %s, want awaiting_approval: the text approved is not the branch's", got.State)
	}
	if got := f.hub.Ref(forkOf(n), branchOf(n)); got != moved {
		t.Errorf("the item's branch is at %s, want it left at %s", got, moved)
	}
	if pushes := f.hub.Pushes(); len(pushes) != 0 {
		t.Errorf("the hub received the pushes %+v, want none", pushes)
	}
	if spec := f.packageAt(t, n, moved); spec.Status != "draft" {
		t.Errorf("the package at the branch's head has the status %q, want it left a draft", spec.Status)
	}
	if got := f.entries(t, n, "plan_approved"); len(got) != 0 {
		t.Errorf("the thread holds the entries plan_approved %q, want none", got)
	}
	ds := f.open(t, n)
	if len(ds) != 1 || ds[0].ID == first.ID || ds[0].Recommended != "revise" {
		t.Fatalf("the item has the open decisions %+v, want a new one that recommends revise", ds)
	}
	last := ds[0].Evidence[len(ds[0].Evidence)-1]
	if last.Label != "activation failed" || !strings.Contains(last.Text, moved) || !strings.Contains(last.Text, accepted) {
		t.Errorf("the new decision's last evidence is %+v, want activation failed naming the branch's head %s and the accepted %s", last, moved, accepted)
	}
	// The plan still shows the accepted text.
	if p := f.stored(t, n); p.Head != accepted {
		t.Errorf("the plan's head is %s, want the accepted %s", p.Head, accepted)
	}

	// Sent back, the plan is reviewed at what the branch holds before
	// anything of it is approved.
	f.answer(t, ds[0], "revise", "Review what the branch holds")
	if err := f.await(t, n); err != nil {
		t.Fatalf("StepAwaiting after revise = %v, want nil", err)
	}
	sessions := len(f.sessions.asked())
	f.steps(t, n, 1)
	if asked := f.sessions.asked()[sessions:]; len(asked) != 0 {
		t.Errorf("the step asked for the sessions %+v, want the branch's package taken without one", asked)
	}
	if p := f.stored(t, n); p.Phase != plan.PhaseReview || p.Head != moved || len(p.Pending) != 1 {
		t.Errorf("the plan is %+v, want it in review at the branch's head %s with the person's comment pending", p, moved)
	}
}

func TestTakeRestored_AcceptsThePlanAtABranchHeadThatHoldsTheKeptText(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// pushed is what the branch holds on top of the accepted head, nil
		// for a branch left there.
		pushed func(t *testing.T) map[string]string
		taken  bool
	}{
		{"a head with the kept text", func(*testing.T) map[string]string { return map[string]string{"README.md": "restored\n"} }, true},
		{"a head with another text", func(t *testing.T) map[string]string { return plannerPackage(t, pkgRevised) }, false},
		{"the accepted head", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newFixture(t)
			it, accepted := f.awaiting(t, pkgGreeting)
			n := it.Number
			before, err := f.svc.Kept(ctx, n)
			if err != nil {
				t.Fatalf("Kept: %v", err)
			}
			want := accepted
			if c.pushed != nil {
				if head := f.push(t, n, c.pushed(t)); c.taken {
					want = head
				}
			}

			if err := f.svc.TakeRestored(ctx, n); err != nil {
				t.Fatalf("TakeRestored = %v, want nil", err)
			}

			if p := f.stored(t, n); p.Head != want {
				t.Errorf("the plan's head is %s, want %s (accepted at %s)", p.Head, want, accepted)
			}
			kept, err := f.svc.Kept(ctx, n)
			if err != nil {
				t.Fatalf("Kept after TakeRestored: %v", err)
			}
			if kept.Head != want || !maps.EqualFunc(kept.Files, before.Files, bytes.Equal) {
				t.Errorf("the kept package is of %s with the files %v, want the files accepted, kept for %s", kept.Head, slices.Sorted(maps.Keys(kept.Files)), want)
			}
		})
	}
}

func TestStepAwaiting_TriesAgainWhenTheActivationDidNotRun(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name string
		// program makes the program run in place of the activation.
		program func(t *testing.T) string
		// timeout is how long the activation may run, zero for the
		// service's own, and want what the error then says.
		timeout time.Duration
		want    string
	}{
		{name: "a program that is not there", program: func(t *testing.T) string { return filepath.Join(t.TempDir(), "missing") }},
		{name: "a program that cannot be run", program: func(t *testing.T) string {
			file := filepath.Join(t.TempDir(), "nightshiftd")
			if err := os.WriteFile(file, []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			return file
		}},
		{name: "a program that says it was called wrongly", program: func(t *testing.T) string {
			file := filepath.Join(t.TempDir(), "nightshiftd")
			if err := os.WriteFile(file, []byte("#!/bin/sh\necho usage >&2\nexit 2\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			return file
		}},
		{name: "a program that runs out of time", timeout: 200 * time.Millisecond, want: "timed out after 200ms",
			program: func(t *testing.T) string {
				file := filepath.Join(t.TempDir(), "nightshiftd")
				// Exit code 1 would be a refusal, had the program been left to end.
				if err := os.WriteFile(file, []byte("#!/bin/sh\nsleep 60\necho refused >&2\nexit 1\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				return file
			}},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			program := r.program(t)
			f := newFixture(t, activating(t, &command.Runner{}), func(c *plan.Config) {
				c.Executable, c.ActivationTimeout = program, r.timeout
			})
			it, accepted := f.awaiting(t, pkgGreeting)
			n := it.Number
			f.approve(t, n)

			err := f.await(t, n)

			if err == nil {
				t.Fatal("StepAwaiting = nil for an activation that did not run, want an error, so that the approval is carried out again")
			}
			if !strings.Contains(err.Error(), r.want) {
				t.Errorf("StepAwaiting = %v, want an error that says %q", err, r.want)
			}
			if got := f.get(t, n); got.State != item.StateAwaitingApproval {
				t.Errorf("the item is %s, want awaiting_approval", got.State)
			}
			if ds := f.open(t, n); len(ds) != 0 {
				t.Errorf("the item has the open decisions %+v, want none: the package was not refused", ds)
			}
			if p := f.stored(t, n); p.Answer == nil || p.Answer.Option != "approve" || len(p.Evidence) != 0 {
				t.Errorf("the plan holds the answer %+v and the evidence %+v, want approve kept and no failure recorded", p.Answer, p.Evidence)
			}
			if got := f.entries(t, n, "activation_failed"); len(got) != 0 {
				t.Errorf("the thread holds the entries activation_failed %q, want none", got)
			}
			if got := f.hub.Ref(forkOf(n), branchOf(n)); got != accepted {
				t.Errorf("the item's branch is at %s, want it left at the accepted %s", got, accepted)
			}
		})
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
