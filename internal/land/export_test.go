package land

import "github.com/agent-fox-dev/nightshift/internal/inbox"

// PolicyHandler is the service's handler of the answer option to a
// policy decision, nil for an option it has none of.
func (s *Service) PolicyHandler(option string) inbox.Handler {
	switch option {
	case OptionAdopt:
		return s.adopt
	case OptionRecheck:
		return s.recheck
	}
	return nil
}
