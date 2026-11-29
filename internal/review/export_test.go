package review

import (
	"context"

	"github.com/agent-fox-dev/nightshift/internal/inbox"
)

// CarryOut calls the handler of the answer of the disagreement decision d
// directly, as the inbox does when it carries an answer out a second
// time.
func CarryOut(ctx context.Context, s *Service, d inbox.Decision) error {
	return s.handlers()[d.Answer.Option](ctx, d)
}
