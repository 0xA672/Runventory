package github

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"time"
)

// AuthSource identifies where a GitHub token was found. Making this a named
// type turns the resolution order from a comment into a type-checked set of
// constants: the CLI, tests and diagnostics all agree on the vocabulary.
type AuthSource string

const (
	// AuthFlag means the token was passed explicitly (--token).
	AuthFlag AuthSource = "flag"
	// AuthGHToken means the token came from the GH_TOKEN environment variable.
	AuthGHToken AuthSource = "GH_TOKEN"
	// AuthGitHubToken means the token came from the GITHUB_TOKEN environment variable.
	AuthGitHubToken AuthSource = "GITHUB_TOKEN"
	// AuthGHCLI means the token was retrieved from the GitHub CLI credential store.
	AuthGHCLI AuthSource = "gh auth token"
	// AuthNone means no token was found.
	AuthNone AuthSource = "none"
)

// Found reports whether a token was resolved.
func (s AuthSource) Found() bool { return s != AuthNone }

// Credentials is a resolved GitHub token together with the source it came
// from. Source never contains the token value and is safe to log.
type Credentials struct {
	Token  string     `json:"-"`
	Source AuthSource `json:"source"`
}

// TokenRunner runs an external command and returns its trimmed stdout. It
// exists so credential resolution can be tested without the GitHub CLI.
type TokenRunner func(ctx context.Context, name string, args ...string) (string, error)

// ResolveCredentials finds a token in the documented order:
//
//  1. explicit configuration (the --token flag),
//  2. GH_TOKEN,
//  3. GITHUB_TOKEN,
//  4. the GitHub CLI credential store, if `gh` is installed.
//
// A missing token is not an error: unauthenticated requests still work for
// public repositories, and the API reports the real failure if one is needed.
func ResolveCredentials(ctx context.Context, explicit string, run TokenRunner) Credentials {
	if t := strings.TrimSpace(explicit); t != "" {
		return Credentials{Token: t, Source: AuthFlag}
	}
	if t := strings.TrimSpace(os.Getenv("GH_TOKEN")); t != "" {
		return Credentials{Token: t, Source: AuthGHToken}
	}
	if t := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); t != "" {
		return Credentials{Token: t, Source: AuthGitHubToken}
	}
	if run != nil {
		ghCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		out, err := run(ghCtx, "gh", "auth", "token")
		if err == nil {
			if t := strings.TrimSpace(out); t != "" && !strings.ContainsAny(t, " \n\t") {
				return Credentials{Token: t, Source: AuthGHCLI}
			}
		}
	}
	return Credentials{Source: AuthNone}
}

// ExecTokenRunner is the default TokenRunner.
func ExecTokenRunner(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.Output()
	return string(out), err
}
