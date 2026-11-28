package session

import "io"

// ProviderVars is providerVars, for the tests of package session_test.
var ProviderVars = providerVars

// WithAwaitExit replaces the helper's wait for its command, for a test of
// a machine that cannot wait without reaping.
func WithAwaitExit(f func(pid int) error) HelperOption {
	return func(c *helperConfig) { c.awaitExit = f }
}

// NewStreamWriter is the writer of a session's two stream files.
func NewStreamWriter(w io.Writer, secrets []string, onError func(error)) interface {
	io.Writer
	Flush()
} {
	return newStreamWriter(w, secrets, onError)
}
