package session

import "io"

// ProviderVars is providerVars, for the tests of package session_test.
var ProviderVars = providerVars

// NewStreamWriter is the writer of a session's two stream files.
func NewStreamWriter(w io.Writer, secrets []string, onError func(error)) interface {
	io.Writer
	Flush()
} {
	return newStreamWriter(w, secrets, onError)
}
