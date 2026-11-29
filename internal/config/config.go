// Package config loads the daemon's configuration file.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Config is the daemon's configuration. Later packages add their keys
// here; a key the struct does not hold is refused by Load.
type Config struct {
	Listen    string `toml:"listen"`
	TokenFile string `toml:"token_file"`
	// ClonesDir holds the workspaces' clones, one directory per slug.
	ClonesDir string         `toml:"clones_dir"`
	Store     StoreConfig    `toml:"store"`
	Hub       HubConfig      `toml:"hub"`
	Notify    NotifyConfig   `toml:"notify"`
	Roles     RolesConfig    `toml:"roles"`
	Sessions  SessionsConfig `toml:"sessions"`
	Items     ItemsConfig    `toml:"items"`
	Limits    LimitsConfig   `toml:"limits"`
	Gate      GateConfig     `toml:"gate"`
	Brief     BriefConfig    `toml:"brief"`
}

// BriefConfig is the [brief] table.
type BriefConfig struct {
	// At is the time of day, HH:MM on the 24-hour clock in the daemon's
	// time zone, the daily brief is made at.
	At string `toml:"at"`
}

// GateConfig is the [gate] table.
type GateConfig struct {
	// Timeout is how long each command of a package's gate may run.
	Timeout time.Duration `toml:"timeout"`
}

// RolesConfig is the [roles] tables: the model of each role, and the
// reviewer's provider.
type RolesConfig struct {
	Planner     ModelRole    `toml:"planner"`
	Implementer ModelRole    `toml:"implementer"`
	Reviewer    ReviewerRole `toml:"reviewer"`
}

// ModelRole is the table of a role that runs on claude: its model alone.
type ModelRole struct {
	Model string `toml:"model"`
}

// ReviewerRole is the [roles.reviewer] table: the reviewer runs on any
// provider agentkit-go lists.
type ReviewerRole struct {
	Provider string `toml:"provider"`
	Model    string `toml:"model"`
}

// SessionsConfig is the [sessions] table.
type SessionsConfig struct {
	// User is the operating-system user sessions and every command run
	// as; it wins over Unisolated.
	User string `toml:"user"`
	// Unisolated runs them as the daemon's user when no User is set.
	Unisolated bool `toml:"unisolated"`
	// Dir holds the clones and the files of the sessions; by default
	// "nightshift" in the session user's home directory, or
	// ~/.nightshift/work without a session user. Empty when the session
	// user cannot be looked up, which the sessions start check reports.
	Dir string `toml:"dir"`
	// Stall is how long a session may write nothing before it is ended.
	Stall time.Duration `toml:"stall"`
	// MaxTokens is how many tokens one session may use.
	MaxTokens int64 `toml:"max_tokens"`
	// MaxParallel is how many sessions run at once.
	MaxParallel int `toml:"max_parallel"`
}

// ItemsConfig is the [items] table.
type ItemsConfig struct {
	// MaxSessions is how many implementer and reviewer sessions an item
	// runs before the person is asked.
	MaxSessions int `toml:"max_sessions"`
}

// LimitsConfig is the [limits] table.
type LimitsConfig struct {
	// DailyTokens is the daily token limit a workspace is registered with
	// when it names none of its own.
	DailyTokens int64 `toml:"daily_tokens"`
}

// StoreConfig is the [store] table.
type StoreConfig struct {
	Path string `toml:"path"`
}

// HubConfig is the [hub] table.
type HubConfig struct {
	Endpoint      string `toml:"endpoint"`
	WorkerToken   string `toml:"worker_token"`
	ApproverToken string `toml:"approver_token"`
}

// NotifyConfig is the [notify] table.
type NotifyConfig struct {
	// Command is run with sh -c, with one JSON document of the event on its
	// standard input, each time the person is to be told of one; empty, as
	// by default, tells nobody.
	Command string `toml:"command"`
}

// Defaults of the keys a file may omit.
const (
	DefaultListen    = "127.0.0.1:7878"
	DefaultTokenFile = "~/.nightshift/token"
	DefaultStorePath = "~/.nightshift/store.db"
	DefaultClonesDir = "~/.nightshift/clones"
	// DefaultWorkDir is sessions.dir when no session user is configured.
	DefaultWorkDir = "~/.nightshift/work"

	DefaultMaxParallel = 3
	DefaultMaxSessions = 12
	DefaultStall       = 30 * time.Minute
	DefaultMaxTokens   = 10_000_000
	DefaultDailyTokens = 50_000_000
	// DefaultGateTimeout is gate.timeout when the file omits it.
	DefaultGateTimeout = 30 * time.Minute
	// DefaultBriefAt is brief.at when the file omits it.
	DefaultBriefAt = "08:00"
)

// briefAt is the form of brief.at: a time from 00:00 to 23:59, two digits
// each.
var briefAt = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

// DefaultPath is the configuration file read when no path is given.
func DefaultPath(home string) string {
	return filepath.Join(home, ".nightshift", "config.toml")
}

// Load reads the configuration file at path, or at DefaultPath(home) when
// path is empty. It applies the defaults and expands a leading "~/" of the
// path values against home. The error's text is the reason alone, without
// the name of the start check.
func Load(path, home string) (Config, error) {
	if path == "" {
		if home == "" {
			return Config{}, errors.New("no --config given and the home directory is unknown")
		}
		path = DefaultPath(home)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		// The *PathError names the file already.
		return Config{}, err
	}

	var cfg Config
	md, err := toml.NewDecoder(bytes.NewReader(data)).Decode(&cfg)
	if err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	// A misspelled key would otherwise be ignored silently.
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return Config{}, fmt.Errorf("unknown key %q", undecoded[0].String())
	}

	required := []struct{ key, value string }{
		{"hub.endpoint", cfg.Hub.Endpoint},
		{"hub.worker_token", cfg.Hub.WorkerToken},
		{"hub.approver_token", cfg.Hub.ApproverToken},
	}
	for _, r := range required {
		if r.value == "" {
			return Config{}, fmt.Errorf("%s is not set", r.key)
		}
	}

	if cfg.Listen == "" {
		cfg.Listen = DefaultListen
	}
	if cfg.TokenFile == "" {
		cfg.TokenFile = DefaultTokenFile
	}
	if cfg.Store.Path == "" {
		cfg.Store.Path = DefaultStorePath
	}
	if err := sessionDefaults(&cfg, md); err != nil {
		return Config{}, err
	}
	if !md.IsDefined("brief", "at") {
		cfg.Brief.At = DefaultBriefAt
	}
	if !briefAt.MatchString(cfg.Brief.At) {
		return Config{}, errors.New("brief.at must be HH:MM")
	}
	if cfg.Sessions.Dir == "" && cfg.Sessions.User == "" {
		cfg.Sessions.Dir = DefaultWorkDir
	}
	if cfg.Sessions.Dir, err = expandHome(cfg.Sessions.Dir, home); err != nil {
		return Config{}, fmt.Errorf("sessions.dir: %w", err)
	}
	// The session user cannot write in the daemon's home, so its clones go
	// where it can, unless the file says otherwise.
	if cfg.ClonesDir == "" && cfg.Sessions.User != "" && cfg.Sessions.Dir != "" {
		cfg.ClonesDir = filepath.Join(cfg.Sessions.Dir, "workspaces")
	}
	if cfg.ClonesDir == "" {
		cfg.ClonesDir = DefaultClonesDir
	}
	if cfg.TokenFile, err = expandHome(cfg.TokenFile, home); err != nil {
		return Config{}, fmt.Errorf("token_file: %w", err)
	}
	if cfg.Store.Path, err = expandHome(cfg.Store.Path, home); err != nil {
		return Config{}, fmt.Errorf("store.path: %w", err)
	}
	if cfg.ClonesDir, err = expandHome(cfg.ClonesDir, home); err != nil {
		return Config{}, fmt.Errorf("clones_dir: %w", err)
	}
	return cfg, nil
}

// sessionDefaults gives the session keys and the gate's timeout the file
// omits their defaults and refuses a value out of its range. An omitted key is told from one set to
// zero by the decoder's metadata.
func sessionDefaults(cfg *Config, md toml.MetaData) error {
	defaults := []struct {
		key   []string
		apply func()
	}{
		{[]string{"sessions", "max_parallel"}, func() { cfg.Sessions.MaxParallel = DefaultMaxParallel }},
		{[]string{"items", "max_sessions"}, func() { cfg.Items.MaxSessions = DefaultMaxSessions }},
		{[]string{"sessions", "stall"}, func() { cfg.Sessions.Stall = DefaultStall }},
		{[]string{"sessions", "max_tokens"}, func() { cfg.Sessions.MaxTokens = DefaultMaxTokens }},
		{[]string{"limits", "daily_tokens"}, func() { cfg.Limits.DailyTokens = DefaultDailyTokens }},
		{[]string{"gate", "timeout"}, func() { cfg.Gate.Timeout = DefaultGateTimeout }},
	}
	for _, d := range defaults {
		if !md.IsDefined(d.key...) {
			d.apply()
		}
	}
	switch {
	case cfg.Sessions.MaxParallel < 1 || cfg.Sessions.MaxParallel > 16:
		return errors.New("sessions.max_parallel must be between 1 and 16")
	case cfg.Items.MaxSessions < 2 || cfg.Items.MaxSessions > 100:
		return errors.New("items.max_sessions must be between 2 and 100")
	case cfg.Sessions.Stall <= 0:
		return errors.New("sessions.stall must be greater than 0")
	case cfg.Sessions.MaxTokens <= 0:
		return errors.New("sessions.max_tokens must be greater than 0")
	case cfg.Limits.DailyTokens <= 0:
		return errors.New("limits.daily_tokens must be greater than 0")
	case cfg.Gate.Timeout <= 0:
		return errors.New("gate.timeout must be greater than 0")
	}
	if cfg.Sessions.Dir == "" && cfg.Sessions.User != "" {
		// A user that cannot be looked up leaves the directory empty: the
		// sessions start check names that user, which says more than an
		// error here could.
		if u, err := user.Lookup(cfg.Sessions.User); err == nil && u.HomeDir != "" {
			cfg.Sessions.Dir = filepath.Join(u.HomeDir, "nightshift")
		}
	}
	return nil
}

// expandHome replaces a leading "~/" of path with home.
func expandHome(path, home string) (string, error) {
	rest, ok := strings.CutPrefix(path, "~/")
	if !ok {
		return path, nil
	}
	if home == "" {
		return "", fmt.Errorf("cannot expand %q: the home directory is unknown", path)
	}
	return filepath.Join(home, rest), nil
}
