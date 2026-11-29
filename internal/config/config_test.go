package config_test

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/config"
)

const hubKeys = `
[hub]
endpoint = "http://hub.example:8080"
worker_token = "parley_pat_w1_secret"
approver_token = "parley_pat_a1_secret"
`

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoad_ReadsEveryKeyFromTheFile(t *testing.T) {
	t.Parallel()
	const content = `
listen = "127.0.0.1:9999"
token_file = "/var/lib/nightshift/token"
clones_dir = "~/work/clones"

[store]
path = "~/x.db"

[notify]
command = "notify-send nightshift"

[roles.planner]
model = "opus"
[roles.implementer]
model = "sonnet"
[roles.reviewer]
provider = "openrouter"
model = "gpt-5"

[sessions]
unisolated = true
dir = "~/sessions"
stall = "45m"
max_tokens = 5000
max_parallel = 2

[items]
max_sessions = 20

[limits]
daily_tokens = 7000

[gate]
timeout = "20m"

[brief]
at = "06:30"
` + hubKeys

	tests := []struct {
		name string
		// file is where the configuration is written, relative to the home.
		file string
		// path is what Load is given: empty when --config is absent.
		path func(home string) string
	}{
		{"without a path the default file is read", ".nightshift/config.toml", func(string) string { return "" }},
		{"a given path is read", "elsewhere/nightshift.toml", func(home string) string { return filepath.Join(home, "elsewhere/nightshift.toml") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			writeFile(t, filepath.Join(home, tt.file), content)

			cfg, err := config.Load(tt.path(home), home)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			want := config.Config{
				Listen:    "127.0.0.1:9999",
				TokenFile: "/var/lib/nightshift/token",
				ClonesDir: filepath.Join(home, "work", "clones"),
				Store:     config.StoreConfig{Path: filepath.Join(home, "x.db")},
				Hub: config.HubConfig{
					Endpoint:      "http://hub.example:8080",
					WorkerToken:   "parley_pat_w1_secret",
					ApproverToken: "parley_pat_a1_secret",
				},
				Notify: config.NotifyConfig{Command: "notify-send nightshift"},
				Roles: config.RolesConfig{
					Planner:     config.ModelRole{Model: "opus"},
					Implementer: config.ModelRole{Model: "sonnet"},
					Reviewer:    config.ReviewerRole{Provider: "openrouter", Model: "gpt-5"},
				},
				Sessions: config.SessionsConfig{
					Unisolated:  true,
					Dir:         filepath.Join(home, "sessions"),
					Stall:       45 * time.Minute,
					MaxTokens:   5000,
					MaxParallel: 2,
				},
				Items:  config.ItemsConfig{MaxSessions: 20},
				Limits: config.LimitsConfig{DailyTokens: 7000},
				Gate:   config.GateConfig{Timeout: 20 * time.Minute},
				Brief:  config.BriefConfig{At: "06:30"},
			}
			if cfg != want {
				t.Errorf("Load = %+v, want %+v", cfg, want)
			}
		})
	}
}

func TestLoad_DefaultsOmittedKeys(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	writeFile(t, path, hubKeys)

	cfg, err := config.Load(path, home)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Listen != "127.0.0.1:7878" {
		t.Errorf("Listen = %q, want 127.0.0.1:7878", cfg.Listen)
	}
	if want := filepath.Join(home, ".nightshift", "token"); cfg.TokenFile != want {
		t.Errorf("TokenFile = %q, want %q", cfg.TokenFile, want)
	}
	if want := filepath.Join(home, ".nightshift", "store.db"); cfg.Store.Path != want {
		t.Errorf("Store.Path = %q, want %q", cfg.Store.Path, want)
	}
	if want := filepath.Join(home, ".nightshift", "clones"); cfg.ClonesDir != want {
		t.Errorf("ClonesDir = %q, want %q", cfg.ClonesDir, want)
	}
}

func TestLoad_RejectsBadConfiguration(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// content is nil when no file is written.
		content *string
		// want is the error text, with %s standing for the file's path.
		want string
		// prefixOnly accepts any text after want, for errors whose detail
		// is the TOML decoder's own.
		prefixOnly bool
	}{
		{name: "missing file", want: "open %s: no such file or directory"},
		{name: "malformed", content: ptr("listen = \n" + hubKeys), want: "%s: ", prefixOnly: true},
		{name: "unknown key", content: ptr(strings.Replace(hubKeys, "endpoint", "endpont", 1)), want: `unknown key "hub.endpont"`},
		{name: "unknown key under notify", content: ptr(hubKeys + "[notify]\ncmd = \"x\"\n"), want: `unknown key "notify.cmd"`},
		{name: "no endpoint", content: ptr(dropLine(hubKeys, "endpoint")), want: "hub.endpoint is not set"},
		{name: "no worker token", content: ptr(dropLine(hubKeys, "worker_token")), want: "hub.worker_token is not set"},
		{name: "no approver token", content: ptr(dropLine(hubKeys, "approver_token")), want: "hub.approver_token is not set"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			path := filepath.Join(home, "config.toml")
			if tt.content != nil {
				writeFile(t, path, *tt.content)
			}

			_, err := config.Load(path, home)
			if err == nil {
				t.Fatal("Load succeeded, want an error")
			}
			want := strings.ReplaceAll(tt.want, "%s", path)
			got := err.Error()
			if tt.prefixOnly {
				if !strings.HasPrefix(got, want) || len(got) == len(want) {
					t.Errorf("Load error = %q, want %q followed by the decoder's reason", got, want)
				}
				return
			}
			if got != want {
				t.Errorf("Load error = %q, want %q", got, want)
			}
		})
	}
}

func TestLoad_TakesTheTimeOfTheBriefAsHoursAndMinutes(t *testing.T) {
	t.Parallel()
	const refused = "brief.at must be HH:MM"
	tests := []struct {
		name  string
		lines string
		// want is the error's text; empty when the file loads.
		want string
		// at is the time loaded, when the file loads.
		at string
	}{
		{name: "one digit of hours", lines: "[brief]\nat = \"8:00\"\n", want: refused},
		{name: "hour 24", lines: "[brief]\nat = \"24:00\"\n", want: refused},
		{name: "minute 60", lines: "[brief]\nat = \"08:60\"\n", want: refused},
		{name: "no colon", lines: "[brief]\nat = \"0800\"\n", want: refused},
		{name: "a word", lines: "[brief]\nat = \"noon\"\n", want: refused},
		{name: "empty", lines: "[brief]\nat = \"\"\n", want: refused},
		{name: "seconds", lines: "[brief]\nat = \"08:00:00\"\n", want: refused},
		{name: "midnight", lines: "[brief]\nat = \"00:00\"\n", at: "00:00"},
		{name: "the last minute", lines: "[brief]\nat = \"23:59\"\n", at: "23:59"},
		{name: "absent", at: "08:00"},
		{name: "an empty table", lines: "[brief]\n", at: "08:00"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			path := filepath.Join(home, "config.toml")
			writeFile(t, path, hubKeys+tt.lines)

			cfg, err := config.Load(path, home)
			switch {
			case tt.want != "" && (err == nil || err.Error() != tt.want):
				t.Errorf("Load error = %v, want %q", err, tt.want)
			case tt.want == "" && (err != nil || cfg.Brief.At != tt.at):
				t.Errorf("Load = brief.at %q, %v; want %q", cfg.Brief.At, err, tt.at)
			}
		})
	}
}

func TestLoad_BoundsTheSessionLimits(t *testing.T) {
	t.Parallel()
	defaults := config.Config{
		Sessions: config.SessionsConfig{Stall: 30 * time.Minute, MaxTokens: 10000000, MaxParallel: 3},
		Items:    config.ItemsConfig{MaxSessions: 12},
		Limits:   config.LimitsConfig{DailyTokens: 50000000},
		Gate:     config.GateConfig{Timeout: 30 * time.Minute},
	}
	with := func(change func(*config.Config)) config.Config {
		c := defaults
		change(&c)
		return c
	}
	tests := []struct {
		name  string
		lines string
		// want is the error's text; empty when the file loads.
		want string
		// loaded is what the file loads as, when it does.
		loaded config.Config
	}{
		{name: "max_parallel 0", lines: "[sessions]\nmax_parallel = 0\n", want: "sessions.max_parallel must be between 1 and 16"},
		{name: "max_parallel 17", lines: "[sessions]\nmax_parallel = 17\n", want: "sessions.max_parallel must be between 1 and 16"},
		{name: "max_parallel 1", lines: "[sessions]\nmax_parallel = 1\n", loaded: with(func(c *config.Config) { c.Sessions.MaxParallel = 1 })},
		{name: "max_parallel 16", lines: "[sessions]\nmax_parallel = 16\n", loaded: with(func(c *config.Config) { c.Sessions.MaxParallel = 16 })},
		{name: "max_sessions 1", lines: "[items]\nmax_sessions = 1\n", want: "items.max_sessions must be between 2 and 100"},
		{name: "max_sessions 101", lines: "[items]\nmax_sessions = 101\n", want: "items.max_sessions must be between 2 and 100"},
		{name: "max_sessions 2", lines: "[items]\nmax_sessions = 2\n", loaded: with(func(c *config.Config) { c.Items.MaxSessions = 2 })},
		{name: "max_sessions 100", lines: "[items]\nmax_sessions = 100\n", loaded: with(func(c *config.Config) { c.Items.MaxSessions = 100 })},
		{name: "stall 0s", lines: "[sessions]\nstall = \"0s\"\n", want: "sessions.stall must be greater than 0"},
		{name: "max_tokens 0", lines: "[sessions]\nmax_tokens = 0\n", want: "sessions.max_tokens must be greater than 0"},
		{name: "daily_tokens -1", lines: "[limits]\ndaily_tokens = -1\n", want: "limits.daily_tokens must be greater than 0"},
		{name: "gate timeout 0s", lines: "[gate]\ntimeout = \"0s\"\n", want: "gate.timeout must be greater than 0"},
		{name: "gate timeout -1m", lines: "[gate]\ntimeout = \"-1m\"\n", want: "gate.timeout must be greater than 0"},
		{name: "gate timeout 45m", lines: "[gate]\ntimeout = \"45m\"\n", loaded: with(func(c *config.Config) { c.Gate.Timeout = 45 * time.Minute })},
		{name: "none of the keys", loaded: defaults},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			path := filepath.Join(home, "config.toml")
			writeFile(t, path, hubKeys+tt.lines)

			cfg, err := config.Load(path, home)
			if tt.want != "" {
				if err == nil || err.Error() != tt.want {
					t.Errorf("Load error = %v, want %q", err, tt.want)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			got := config.Config{
				Sessions: config.SessionsConfig{Stall: cfg.Sessions.Stall, MaxTokens: cfg.Sessions.MaxTokens, MaxParallel: cfg.Sessions.MaxParallel},
				Items:    cfg.Items,
				Limits:   cfg.Limits,
				Gate:     cfg.Gate,
			}
			if got != tt.loaded {
				t.Errorf("Load = %+v, want %+v", got, tt.loaded)
			}
			if cfg.Sessions.Unisolated {
				t.Errorf("sessions.unisolated is true, want false by default")
			}
		})
	}
}

func TestLoad_RefusesAStallThatIsNoDuration(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	writeFile(t, path, hubKeys+"[sessions]\nstall = \"soon\"\n")

	_, err := config.Load(path, home)
	if err == nil || !strings.Contains(err.Error(), "sessions.stall") {
		t.Errorf("Load error = %v, want one naming sessions.stall", err)
	}
}

func TestLoad_PlacesTheSessionsDirectoryAndTheClones(t *testing.T) {
	t.Parallel()
	me, err := user.Current()
	if err != nil {
		t.Skipf("the current user cannot be looked up: %v", err)
	}
	tests := []struct {
		name  string
		lines string
		// dir and clones give the expected paths from the daemon's home.
		dir, clones func(home string) string
	}{
		{
			name:   "no session user",
			lines:  "[sessions]\nunisolated = true\n",
			dir:    func(home string) string { return filepath.Join(home, ".nightshift", "work") },
			clones: func(home string) string { return filepath.Join(home, ".nightshift", "clones") },
		},
		{
			name:   "a session user",
			lines:  "[sessions]\nuser = \"" + me.Username + "\"\n",
			dir:    func(string) string { return filepath.Join(me.HomeDir, "nightshift") },
			clones: func(string) string { return filepath.Join(me.HomeDir, "nightshift", "workspaces") },
		},
		{
			name:   "a session user and a directory",
			lines:  "[sessions]\nuser = \"" + me.Username + "\"\ndir = \"~/agents\"\n",
			dir:    func(home string) string { return filepath.Join(home, "agents") },
			clones: func(home string) string { return filepath.Join(home, "agents", "workspaces") },
		},
		{
			name:   "a session user and clones_dir",
			lines:  "clones_dir = \"~/mine\"\n[sessions]\nuser = \"" + me.Username + "\"\n",
			dir:    func(string) string { return filepath.Join(me.HomeDir, "nightshift") },
			clones: func(home string) string { return filepath.Join(home, "mine") },
		},
		{
			name:   "a session user that does not exist",
			lines:  "[sessions]\nuser = \"nightshift-no-such-user\"\n",
			dir:    func(string) string { return "" },
			clones: func(home string) string { return filepath.Join(home, ".nightshift", "clones") },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			path := filepath.Join(home, "config.toml")
			writeFile(t, path, tt.lines+hubKeys)

			cfg, err := config.Load(path, home)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if want := tt.dir(home); cfg.Sessions.Dir != want {
				t.Errorf("sessions.dir = %q, want %q", cfg.Sessions.Dir, want)
			}
			if want := tt.clones(home); cfg.ClonesDir != want {
				t.Errorf("clones_dir = %q, want %q", cfg.ClonesDir, want)
			}
		})
	}
}

func ptr(s string) *string { return &s }

// dropLine removes the line that sets key.
func dropLine(content, key string) string {
	var kept []string
	for line := range strings.SplitSeq(content, "\n") {
		if !strings.HasPrefix(line, key+" ") {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}
