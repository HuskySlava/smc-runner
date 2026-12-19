// Package secret lists the env vars that hold smc's own tokens, so they can be
// kept away from the subprocesses that run AI steps and repo code.
package secret

import (
	"slices"
	"strings"
)

// Env vars with API tokens.
const (
	JiraToken      = "SMC_JIRA_TOKEN"
	BitbucketToken = "SMC_BITBUCKET_TOKEN"
)

// names is the only list of secret env vars; add new tokens here.
var names = []string{JiraToken, BitbucketToken}

// Is reports whether the env var called name holds a secret.
func Is(name string) bool { return slices.Contains(names, name) }

// Strip returns env (KEY=value entries) without the secrets.
func Strip(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); !Is(k) {
			out = append(out, kv)
		}
	}
	return out
}
