package session_test

import (
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/config"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

func TestCheckRoles_NamesTheFirstRoleThatCannotRun(t *testing.T) {
	t.Parallel()
	good := config.RolesConfig{
		Planner:     config.ModelRole{Model: "opus"},
		Implementer: config.ModelRole{Model: "sonnet"},
		Reviewer:    config.ReviewerRole{Provider: "anthropic", Model: "opus"},
	}
	with := func(change func(*config.RolesConfig)) config.RolesConfig {
		r := good
		change(&r)
		return r
	}
	tests := []struct {
		name  string
		roles config.RolesConfig
		// want is the error's text; empty when the roles can run.
		want string
	}{
		{"planner model empty", with(func(r *config.RolesConfig) { r.Planner.Model = "" }), "planner names no model"},
		{"implementer model empty", with(func(r *config.RolesConfig) { r.Implementer.Model = "" }), "implementer names no model"},
		{"reviewer model empty", with(func(r *config.RolesConfig) { r.Reviewer.Model = "" }), "reviewer names no model"},
		{"reviewer provider empty", with(func(r *config.RolesConfig) { r.Reviewer.Provider = "" }), "reviewer names no provider"},
		{"unknown provider", with(func(r *config.RolesConfig) { r.Reviewer.Provider = "acme" }), `unknown provider "acme"`},
		{"two faults at once", with(func(r *config.RolesConfig) {
			r.Implementer.Model = ""
			r.Reviewer.Provider = "acme"
		}), "implementer names no model"},
		{"provider with spaces and capitals", with(func(r *config.RolesConfig) { r.Reviewer.Provider = " Anthropic " }), ""},
		{"provider ollama", with(func(r *config.RolesConfig) { r.Reviewer.Provider = "ollama" }), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := session.CheckRoles(tt.roles)
			got := ""
			if err != nil {
				got = err.Error()
			}
			if got != tt.want {
				t.Errorf("CheckRoles = %q, want %q", got, tt.want)
			}
		})
	}
}
