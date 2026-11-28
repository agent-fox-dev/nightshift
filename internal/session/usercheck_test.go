package session_test

import (
	"context"
	"errors"
	"os"
	"os/user"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/session"
)

// stubRun is a run function that records each command it is asked to run
// and answers it from answer, keyed by the command's argument list.
type stubRun struct {
	mu     sync.Mutex
	ran    []string
	answer func(ctx context.Context, argv string) (session.Result, error)
}

func (s *stubRun) run(ctx context.Context, c session.Command) (session.Result, error) {
	argv := strings.Join(c.Argv, " ")
	s.mu.Lock()
	s.ran = append(s.ran, argv)
	s.mu.Unlock()
	return s.answer(ctx, argv)
}

func (s *stubRun) commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.ran)
}

func exited(code int, stderr string) (session.Result, error) {
	return session.Result{Outcome: session.Outcome{ExitCode: code}, Stderr: []byte(stderr)}, nil
}

func TestCheckUser_ReportsTheFirstQuestionThatFails(t *testing.T) {
	t.Parallel()
	me, err := user.Current()
	if err != nil {
		t.Skipf("the current user cannot be looked up: %v", err)
	}
	const configFile, tokenFile, storeFile = "/etc/nightshift/config.toml", "/etc/nightshift/token", "/var/nightshift/store.db"
	files := []string{configFile, tokenFile, storeFile}
	lookup := func(name string) (*user.User, error) {
		switch name {
		case "agent":
			return &user.User{Username: "agent", Uid: strconv.Itoa(os.Getuid() + 1000), HomeDir: "/home/agent"}, nil
		case "me":
			return &user.User{Username: "me", Uid: strconv.Itoa(os.Getuid()), HomeDir: "/home/me"}, nil
		}
		return nil, user.UnknownUserError(name)
	}
	// holds answers every question so that the check passes; a row changes
	// the answer to one.
	holds := func(ctx context.Context, argv string) (session.Result, error) {
		switch {
		case argv == "true":
			return exited(0, "")
		case strings.HasPrefix(argv, "test -r "):
			return exited(1, "")
		case argv == "claude --version":
			return exited(0, "")
		}
		return exited(127, "unexpected command "+argv)
	}
	answering := func(change map[string]func(context.Context) (session.Result, error)) func(context.Context, string) (session.Result, error) {
		return func(ctx context.Context, argv string) (session.Result, error) {
			if f, ok := change[argv]; ok {
				return f(ctx)
			}
			return holds(ctx, argv)
		}
	}
	readable := func(context.Context) (session.Result, error) { return exited(0, "") }
	// unanswered is a command that ends only when its caller gives up.
	unanswered := func(ctx context.Context) (session.Result, error) {
		<-ctx.Done()
		return session.Result{}, ctx.Err()
	}
	isolated := []string{"true", "test -r " + configFile, "test -r " + tokenFile, "test -r " + storeFile, "claude --version"}

	tests := []struct {
		name string
		cfg  session.UserCheckConfig
		// answer answers the commands; nil is holds.
		answer func(context.Context, string) (session.Result, error)
		// want is the error's text; empty when the check passes.
		want string
		// ran is the commands the check asked for, in order.
		ran []string
	}{
		{name: "no user and not unisolated", cfg: session.UserCheckConfig{}, want: "no user configured; set [sessions].user or [sessions].unisolated"},
		{name: "a user unknown to the machine", cfg: session.UserCheckConfig{User: "ghost"}, want: `user "ghost" does not exist`},
		{name: "the daemon's own user", cfg: session.UserCheckConfig{User: "me"}, want: `user "me" is the daemon's user`},
		{
			name: "the probe cannot run",
			cfg:  session.UserCheckConfig{User: "agent"},
			answer: answering(map[string]func(context.Context) (session.Result, error){"true": func(context.Context) (session.Result, error) {
				return exited(1, "sudo: a password is required\nsecond line\n")
			}}),
			want: `cannot run as "agent": sudo: a password is required`,
			ran:  []string{"true"},
		},
		{
			name:   "the probe does not answer in time",
			cfg:    session.UserCheckConfig{User: "agent"},
			answer: answering(map[string]func(context.Context) (session.Result, error){"true": unanswered}),
			want:   `cannot run as "agent": timeout`,
			ran:    isolated[:1],
		},
		{
			name:   "a file's question does not answer in time",
			cfg:    session.UserCheckConfig{User: "agent"},
			answer: answering(map[string]func(context.Context) (session.Result, error){"test -r " + tokenFile: unanswered}),
			want:   `cannot run as "agent": timeout`,
			ran:    isolated[:3],
		},
		{
			name:   "the store opens for reading as the user",
			cfg:    session.UserCheckConfig{User: "agent"},
			answer: answering(map[string]func(context.Context) (session.Result, error){"test -r " + storeFile: readable}),
			want:   `user "agent" can read ` + storeFile,
			ran:    isolated[:4],
		},
		{
			name: "config and token both readable",
			cfg:  session.UserCheckConfig{User: "agent"},
			answer: answering(map[string]func(context.Context) (session.Result, error){
				"test -r " + configFile: readable,
				"test -r " + tokenFile:  readable,
			}),
			want: `user "agent" can read ` + configFile,
			ran:  isolated[:2],
		},
		{
			name: "claude exits 127",
			cfg:  session.UserCheckConfig{User: "agent"},
			answer: answering(map[string]func(context.Context) (session.Result, error){"claude --version": func(context.Context) (session.Result, error) {
				return exited(127, "exec: \"claude\": executable file not found in $PATH\n")
			}}),
			want: `claude is not available to "agent": exec: "claude": executable file not found in $PATH`,
			ran:  isolated,
		},
		{
			name: "claude does not answer in time",
			cfg:  session.UserCheckConfig{User: "agent"},
			answer: answering(map[string]func(context.Context) (session.Result, error){"claude --version": func(ctx context.Context) (session.Result, error) {
				<-ctx.Done()
				return session.Result{}, ctx.Err()
			}}),
			want: `claude is not available to "agent": timeout`,
			ran:  isolated,
		},
		{name: "a user that holds every answer", cfg: session.UserCheckConfig{User: "agent"}, ran: isolated},
		{
			name:   "a user wins over unisolated",
			cfg:    session.UserCheckConfig{User: "agent", Unisolated: true},
			answer: answering(map[string]func(context.Context) (session.Result, error){"test -r " + configFile: readable}),
			want:   `user "agent" can read ` + configFile,
			ran:    isolated[:2],
		},
		{name: "unisolated asks only for claude", cfg: session.UserCheckConfig{Unisolated: true}, ran: []string{"claude --version"}},
		{
			name: "unisolated without claude",
			cfg:  session.UserCheckConfig{Unisolated: true},
			answer: answering(map[string]func(context.Context) (session.Result, error){"claude --version": func(context.Context) (session.Result, error) {
				return session.Result{}, errors.New("cannot start the helper")
			}}),
			want: `claude is not available to "` + me.Username + `": cannot start the helper`,
			ran:  []string{"claude --version"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := tt.cfg
			cfg.Files = files
			stub := &stubRun{answer: tt.answer}
			if stub.answer == nil {
				stub.answer = holds
			}

			start := time.Now()
			err := session.CheckUser(t.Context(), cfg, session.CheckDeps{Lookup: lookup, Run: stub.run, Timeout: 50 * time.Millisecond})

			got := ""
			if err != nil {
				got = err.Error()
			}
			if got != tt.want {
				t.Errorf("CheckUser = %q, want %q", got, tt.want)
			}
			if ran := stub.commands(); !slices.Equal(ran, tt.ran) {
				t.Errorf("the check ran %q, want %q", ran, tt.ran)
			}
			if elapsed := time.Since(start); elapsed > 5*time.Second {
				t.Errorf("the check took %v, want it bounded by its timeout", elapsed)
			}
		})
	}
}
