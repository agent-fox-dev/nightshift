// Package session runs the agent sessions of the work items, and every
// command of the daemon, as the session user: through the helper, which is
// nightshiftd started again in a mode of its own as that user.
package session

import (
	"fmt"
	"slices"
	"strings"

	"github.com/agent-fox-dev/agentkit-go/catalog"

	"github.com/agent-fox-dev/nightshift/internal/config"
)

// CheckRoles reports the first role of roles that cannot run: a role
// without a model, in the order planner, implementer, reviewer, then a
// reviewer without a provider or with one agentkit-go does not list. The
// provider is compared trimmed and without regard to case. The error's
// text is the reason alone.
func CheckRoles(roles config.RolesConfig) error {
	models := []struct{ role, model string }{
		{"planner", roles.Planner.Model},
		{"implementer", roles.Implementer.Model},
		{"reviewer", roles.Reviewer.Model},
	}
	for _, m := range models {
		if strings.TrimSpace(m.model) == "" {
			return fmt.Errorf("%s names no model", m.role)
		}
	}
	provider := strings.ToLower(strings.TrimSpace(roles.Reviewer.Provider))
	if provider == "" {
		return fmt.Errorf("reviewer names no provider")
	}
	if !slices.Contains(catalog.Providers(), provider) {
		return fmt.Errorf("unknown provider %q", strings.TrimSpace(roles.Reviewer.Provider))
	}
	return nil
}
