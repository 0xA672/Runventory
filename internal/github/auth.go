package github

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Credentials is a resolved GitHub token together with the source it came
// from. Source never contains the token value and is safe to log.
type Credentials struct {
	Token  string `json:"-"`
	Source string `json:"source"`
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
		return Credentials{Token: t, Source: "flag"}
	}
	if t := strings.TrimSpace(os.Getenv("GH_TOKEN")); t != "" {
		return Credentials{Token: t, Source: "GH_TOKEN"}
	}
	if t := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); t != "" {
		return Credentials{Token: t, Source: "GITHUB_TOKEN"}
	}
	if run != nil {
		ghCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		out, err := run(ghCtx, "gh", "auth", "token")
		if err == nil {
			if t := strings.TrimSpace(out); t != "" && !strings.ContainsAny(t, " \n\t") {
				return Credentials{Token: t, Source: "gh auth token"}
			}
		}
	}
	return Credentials{Source: "none"}
}

// ExecTokenRunner is the default TokenRunner.
func ExecTokenRunner(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.Output()
	return string(out), err
}
