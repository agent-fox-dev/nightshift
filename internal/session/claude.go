package session

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// gitTimeout bounds bringing the item's clone to its branch.
const gitTimeout = 10 * time.Minute

// claudeFlags follow the prompt and the model on claude's command line:
// the stream is one JSON event per line, the session asks nothing, and it
// cannot schedule work that outlives it.
var claudeFlags = []string{
	"--output-format", "stream-json", "--verbose", "--permission-mode", "bypassPermissions",
	"--disallowedTools", "ScheduleWakeup,CronCreate",
}

// resultName is the file of a session's run directory that holds its
// result.
const resultName = "result.json"

var (
	placeholder = regexp.MustCompile(`\{result\}|\{input:([^}]*)\}`)
	inputName   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// expandPrompt replaces {result} in prompt by the path of result.json in
// runDir, and {input:<name>} by the path of the input file name there. A
// name that is not among inputs is an error, and so is an input named as
// the result file, which would pass for the result of a session that wrote
// none.
func expandPrompt(prompt, runDir string, inputs map[string]string) (string, error) {
	for name := range inputs {
		if !inputName.MatchString(name) || name == resultName {
			return "", fmt.Errorf("invalid input name %q", name)
		}
	}
	var unknown error
	out := placeholder.ReplaceAllStringFunc(prompt, func(m string) string {
		if m == "{result}" {
			return filepath.Join(runDir, resultName)
		}
		name := placeholder.FindStringSubmatch(m)[1]
		if _, ok := inputs[name]; !ok {
			if unknown == nil {
				unknown = fmt.Errorf("unknown input %q", name)
			}
			return m
		}
		return filepath.Join(runDir, name)
	})
	return out, unknown
}

// basicHeader is the HTTP header that gives git the token as the Basic
// password, as Parley's git endpoint takes it.
func basicHeader(token string) string {
	return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x:"+token))
}

// secretForms are the texts in which the token could appear.
func secretForms(token string) []string {
	return []string{token, strings.TrimPrefix(basicHeader(token), "Authorization: Basic ")}
}

// gitConfig is git configuration given through the environment, which
// takes precedence over every configuration file and leaves nothing in
// the clone.
func gitConfig(pairs ...[2]string) []string {
	env := []string{"GIT_CONFIG_COUNT=" + strconv.Itoa(len(pairs))}
	for i, kv := range pairs {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	return append(env, "GIT_TERMINAL_PROMPT=0")
}

// originOf is the scheme and host of a git remote, the URL its HTTP
// settings are given for.
func originOf(remote string) (string, error) {
	u, err := url.Parse(remote)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("the fork's git URL %q is no HTTP URL", remote)
	}
	return u.Scheme + "://" + u.Host, nil
}

// bringScript brings the clone in $1 to the branch $3 of the remote $2,
// whose default branch is $4. The clone is made when it does not exist and
// fetched otherwise. The branch is made at the tip of the default branch
// when neither side has it, from the fork's branch when only the fork has
// it, set to the fork's branch when it lacks commits of it, and left as it
// is otherwise. Untracked files are never removed.
const bringScript = `set -e
clone=$1 url=$2 branch=$3 default=$4
mkdir -p -- "$clone"
cd -- "$clone"
if [ -d .git ]; then
	git remote set-url origin "$url"
else
	git init -q --template=
	git remote add origin "$url"
fi
git fetch -q --prune origin
local_ref="refs/heads/$branch" remote_ref="refs/remotes/origin/$branch"
if git rev-parse -q --verify "$local_ref" >/dev/null; then
	git checkout -q "$branch" --
	if git rev-parse -q --verify "$remote_ref" >/dev/null &&
		! git merge-base --is-ancestor "$remote_ref" HEAD; then
		git reset -q --hard "$remote_ref"
	fi
elif git rev-parse -q --verify "$remote_ref" >/dev/null; then
	git checkout -q --no-track -b "$branch" "$remote_ref"
else
	git checkout -q --no-track -b "$branch" "refs/remotes/origin/$default"
fi
`

// bringClone brings the item's clone to the session's branch of the fork,
// as the session user. It returns the origin the session's git settings
// are given for.
func (r *run) bringClone(ctx context.Context) (string, error) {
	s, spec := r.s, r.spec
	if spec.Branch == "" || strings.HasPrefix(spec.Branch, "-") {
		return "", fmt.Errorf("invalid branch %q", spec.Branch)
	}
	fork, err := s.d.Hub.Workspace(ctx, spec.Fork)
	if err != nil {
		return "", err
	}
	if fork.HubURL == nil {
		return "", fmt.Errorf("the fork %s has no git URL", spec.Fork)
	}
	origin, err := originOf(*fork.HubURL)
	if err != nil {
		return "", err
	}
	// git as nightshift runs it in the clone takes no hook, file-system
	// monitor or credential helper of the clone's: the session wrote it.
	env := gitConfig(
		[2]string{"http." + origin + ".extraHeader", basicHeader(r.token.Secret)},
		[2]string{"credential.helper", ""},
		[2]string{"core.hooksPath", os.DevNull},
		[2]string{"core.fsmonitor", "false"},
	)
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	res, err := s.d.Users.Run(ctx, Command{
		Argv: []string{"sh", "-c", bringScript, "sh", r.clone(), *fork.HubURL, spec.Branch, fork.DefaultBranch},
		Env:  env,
	})
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", errors.New(failureOf(res.Stderr, res.ExitCode))
	}
	return origin, nil
}

// failureOf is the reason of a command that exited code: the first line of
// its standard error, or "exit status <code>" when it wrote none.
func failureOf(stderr []byte, code int) string {
	if line := reasonLine(string(stderr)); line != "" {
		return line
	}
	return "exit status " + strconv.Itoa(code)
}

// clone is the clone of the session's item or scope.
func (r *run) clone() string { return filepath.Join(r.dir(), "clone") }

// writeInputs makes the session's run directory and writes its input
// files there, as the session user.
func (r *run) writeInputs(ctx context.Context) error {
	users := r.s.d.Users
	res, err := users.Run(ctx, Command{Argv: []string{"mkdir", "-p", "--", r.runDir}})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return errors.New(failureOf(res.Stderr, res.ExitCode))
	}
	for name, content := range r.spec.Inputs {
		if err := users.WriteFile(ctx, filepath.Join(r.runDir, name), []byte(content)); err != nil {
			return err
		}
	}
	return nil
}

// runClaude runs a planner or implementer session: claude -p in the
// item's clone, with git sending the session's token to the hub and
// naming the session in every push.
func (r *run) runClaude(ctx context.Context) (outcome, reason string) {
	s := r.s
	origin, err := r.bringClone(ctx)
	if err != nil {
		return Failed, r.reasonOf(err)
	}
	if err := r.writeInputs(ctx); err != nil {
		return Failed, r.reasonOf(err)
	}
	argv := append([]string{"claude", "-p", r.prompt, "--model", r.model}, claudeFlags...)
	env := append(gitConfig(
		[2]string{"http." + origin + ".extraHeader", basicHeader(r.token.Secret)},
		[2]string{"push.pushOption", "parley.session=" + r.id},
	), "CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS="+strconv.FormatInt(s.d.Stall.Milliseconds(), 10))
	p, err := s.d.Users.Start(ctx, Command{Argv: argv, Dir: r.clone(), Env: env})
	if err != nil {
		return Failed, r.reasonOf(err)
	}
	st, err := s.follow(p, r.id, secretForms(r.token.Secret), r.observe)
	if err != nil {
		return Failed, r.reasonOf(err)
	}
	r.usage = st.usage()
	if outcome, reason, ok := r.bounded(st); ok {
		return outcome, reason
	}
	switch {
	case st.result != nil && st.result.IsError:
		if line := r.reason(st.result.Result); line != "" {
			return Failed, line
		}
		return Failed, "claude reported an error"
	case st.result == nil && st.outcome.ExitCode != 0:
		return Failed, r.reason(failureOf(st.stderr, st.outcome.ExitCode))
	}
	data, err := s.d.Users.ReadFile(ctx, filepath.Join(r.runDir, resultName))
	if errors.Is(err, fs.ErrNotExist) || err == nil && !json.Valid(data) {
		return Failed, "no result"
	}
	if err != nil {
		return Failed, r.reasonOf(err)
	}
	r.res.ResultFile = json.RawMessage(data)
	return r.accept(ctx)
}

// accept asks the session's accept function about the result that would
// complete it.
func (r *run) accept(ctx context.Context) (outcome, reason string) {
	if r.spec.Accept != nil {
		r.fillResult()
		res := r.res
		res.Outcome = Completed
		if err := r.spec.Accept(ctx, res); err != nil {
			return Failed, r.reason(err.Error())
		}
	}
	return Completed, ""
}

// fillResult gives the result the session's tokens.
func (r *run) fillResult() {
	r.res.Usage = r.usage
	r.res.Tokens = r.usage.Tokens()
}
