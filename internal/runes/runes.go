// Package runes cuts text by characters (Unicode code points) rather than
// by bytes, so that a cut never splits a character.
package runes

// Cut is s cut to its first n characters; s itself when it has no more.
func Cut(s string, n int) string {
	// A text of at most n bytes has at most n characters.
	if len(s) <= n {
		return s
	}
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
