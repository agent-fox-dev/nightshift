package gate

import "time"

// SetMargin makes a run end d after twice the timeout of its commands,
// in place of a minute after it.
func SetMargin(d time.Duration) { margin = d }
