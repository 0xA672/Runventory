// Package discovery resolves the target repository and selects the workflow
// run and jobs to work with.
package discovery

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/runventory/rnv/internal/github"
)

// ParseRemote parses a Git remote URL into a GitHub repository. It accepts
// HTTPS, SSH (scp-like and ssh://) and git:// forms and reports whether the
// remote points at github.com. Credentials embedded in the URL are discarded.
func ParseRemote(raw string) (github.Repo, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return github.Repo{}, false
	}
	s = strings.TrimRight(s, "/")

	if i := strings.Index(s, "://"); i >= 0 {
		u, err := url.Parse(s)
		if err != nil {
			return github.Repo{}, false
		}
		return repoFromHostPath(u.Hostname(), u.Path)
	}

	// scp-like syntax: [user@]host:owner/repo[.git]
	rest := s
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		rest = rest[at+1:]
	}
	colon := strings.Index(rest, ":")
	if colon <= 0 {
		return github.Repo{}, false
	}
	return repoFromHostPath(rest[:colon], rest[colon+1:])
}

func repoFromHostPath(host, path string) (github.Repo, bool) {
	if !strings.EqualFold(host, "github.com") {
		return github.Repo{}, false
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		return github.Repo{}, false
	}
	owner, name := parts[0], parts[1]
	if owner == "" || name == "" || strings.EqualFold(name, "tree") {
		return github.Repo{}, false
	}
	return github.Repo{Owner: owner, Name: name}, true
}

// ErrGitUnavailable means the git executable could not be run.
var ErrGitUnavailable = errors.New("git is not available")

// ErrNoGitHubRemote means no remote resolves to github.com.
var ErrNoGitHubRemote = errors.New("no GitHub remote found")

// ErrAmbiguousRepo means several GitHub remotes point at different repositories.
var ErrAmbiguousRepo = errors.New("ambiguous GitHub remote")

// Remote is one configured git remote.
type Remote struct {
	Name string
	URL  string
	Repo github.Repo
}

// GitRunner executes git in dir and returns trimmed stdout.
type GitRunner func(ctx context.Context, dir string, args ...string) (string, error)

// ListRemotes enumerates configured remotes and the GitHub repositories they
// point at. Non-GitHub remotes are returned with an empty Repo.
func ListRemotes(ctx context.Context, dir string, run GitRunner) ([]Remote, error) {
	out, err := run(ctx, dir, "remote", "-v")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrGitUnavailable, err)
	}
	seen := map[string]int{}
	var remotes []Remote
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 2 {
			continue
		}
		name, urlStr := fields[0], fields[1]
		if len(fields) >= 3 && fields[2] != "(fetch)" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = len(remotes)
		repo, _ := ParseRemote(urlStr)
		remotes = append(remotes, Remote{Name: name, URL: urlStr, Repo: repo})
	}
	return remotes, nil
}

// DetectRepo chooses the GitHub repository for the working tree.
//
// Preference order: origin, upstream, then a single distinct GitHub remote.
// Several distinct GitHub remotes without origin or upstream is reported as
// ambiguous instead of being guessed.
func DetectRepo(ctx context.Context, dir string, run GitRunner) (github.Repo, string, error) {
	remotes, err := ListRemotes(ctx, dir, run)
	if err != nil {
		return github.Repo{}, "", err
	}
	byName := map[string]github.Repo{}
	var distinct []github.Repo
	for _, r := range remotes {
		if r.Repo.Owner == "" {
			continue
		}
		byName[r.Name] = r.Repo
		dup := false
		for _, d := range distinct {
			if d == r.Repo {
				dup = true
			}
		}
		if !dup {
			distinct = append(distinct, r.Repo)
		}
	}
	if len(distinct) == 0 {
		return github.Repo{}, "", fmt.Errorf("%w in %s; use --repo owner/name", ErrNoGitHubRemote, dir)
	}
	for _, preferred := range []string{"origin", "upstream"} {
		if r, ok := byName[preferred]; ok {
			return r, preferred, nil
		}
	}
	if len(distinct) == 1 {
		return distinct[0], "only GitHub remote", nil
	}
	names := make([]string, 0, len(distinct))
	for _, r := range distinct {
		names = append(names, r.String())
	}
	sort.Strings(names)
	return github.Repo{}, "", fmt.Errorf("%w: %s; use --repo owner/name", ErrAmbiguousRepo, strings.Join(names, ", "))
}

// ResolveCommit resolves rev to a full commit SHA. Empty and "HEAD" mean the
// current commit. A value that git cannot resolve but that looks like a hash is
// accepted verbatim.
func ResolveCommit(ctx context.Context, dir string, rev string, run GitRunner) (string, error) {
	rev = strings.TrimSpace(rev)
	if rev == "" || strings.EqualFold(rev, "HEAD") {
		out, err := run(ctx, dir, "rev-parse", "HEAD")
		if err != nil {
			return "", fmt.Errorf("cannot determine current commit: %w", err)
		}
		return strings.TrimSpace(out), nil
	}
	if out, err := run(ctx, dir, "rev-parse", "--verify", rev+"^{commit}"); err == nil {
		if sha := strings.TrimSpace(out); sha != "" {
			return sha, nil
		}
	}
	if looksLikeSHA(rev) {
		return strings.ToLower(rev), nil
	}
	return "", fmt.Errorf("cannot resolve commit %q", rev)
}

// CurrentBranch returns the checked-out branch, or "" when HEAD is detached.
func CurrentBranch(ctx context.Context, dir string, run GitRunner) (string, error) {
	out, err := run(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", err
	}
	b := strings.TrimSpace(out)
	if b == "HEAD" {
		return "", nil
	}
	return b, nil
}

func looksLikeSHA(s string) bool {
	if len(s) < 7 || len(s) > 40 {
		return false
	}
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// shortSHA abbreviates a commit hash for messages.
func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
