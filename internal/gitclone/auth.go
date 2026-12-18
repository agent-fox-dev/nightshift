package gitclone

import (
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
)

// BasicHeader is the HTTP header that gives git the token as the Basic
// password, as Parley's git endpoint takes it.
func BasicHeader(token string) string {
	return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x:"+token))
}

// SecretForms are the texts in which the token could appear: itself and
// its Basic credential.
func SecretForms(token string) []string {
	return []string{token, strings.TrimPrefix(BasicHeader(token), "Authorization: Basic ")}
}

// Redact takes every form of the token out of text; an empty token takes
// nothing out.
func Redact(text, token string) string {
	if token == "" {
		return text
	}
	for _, secret := range SecretForms(token) {
		text = strings.ReplaceAll(text, secret, "<redacted>")
	}
	return text
}

// Config is git configuration given through the environment, which takes
// precedence over every configuration file and leaves nothing in the
// clone, with no prompt that could wait for a person.
func Config(pairs ...[2]string) []string {
	env := []string{"GIT_CONFIG_COUNT=" + strconv.Itoa(len(pairs))}
	for i, kv := range pairs {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	return append(env, "GIT_TERMINAL_PROMPT=0")
}
