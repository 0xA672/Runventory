package discovery

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestParseRemote(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"https://github.com/owner/repo.git", "owner/repo", true},
		{"https://github.com/owner/repo", "owner/repo", true},
		{"https://github.com/owner/repo/", "owner/repo", true},
		{"http://github.com/owner/repo.git", "owner/repo", true},
		{"git@github.com:owner/repo.git", "owner/repo", true},
		{"git@github.com:owner/repo", "owner/repo", true},
		{"ssh://git@github.com/owner/repo.git", "owner/repo", true},
		{"ssh://git@github.com:22/owner/repo.git", "owner/repo", true},
		{"git://github.com/owner/repo.git", "owner/repo", true},
		{"https://user:secret-token@github.com/owner/repo.git", "owner/repo", true},
		{"https://gitlab.com/owner/repo.git", "", false},
		{"git@gitlab.com:owner/repo.git", "", false},
		{"https://github.com/owner", "", false},
		{"https://github.com/", "", false},
		{"", "", false},
		{"not a url", "", false},
	}
	for _, tc := range cases {
		repo, ok := ParseRemote(tc.in)
		if ok != tc.ok {
			t.Fatalf("ParseRemote(%q) ok = %v, want %v", tc.in, ok, tc.ok)
		}
		if ok && repo.String() != tc.want {
			t.Fatalf("ParseRemote(%q) = %q, want %q", tc.in, repo.String(), tc.want)
		}
	}
}

func TestParseRemoteDropsCredentials(t *testing.T) {
	repo, ok := ParseRemote("https://x-access-token:ghp_SECRET@github.com/owner/repo.git")
	if !ok {
		t.Fatal("expected a GitHub repo")
	}
	if strings.Contains(repo.String(), "ghp_SECRET") {
		t.Fatalf("credentials leaked into repo identity: %s", repo.String())
	}
	if repo.String() != "owner/repo" {
		t.Fatalf("got %s", repo.String())
	}
}

// fakeGit responds with canned output keyed by "sub command".
func fakeGit(t *testing.T, responses map[string]string) GitRunner {
	t.Helper()
	return func(_ context.Context, _ string, args ...string) (string, error) {
		key := strings.Join(args, " ")
		if v, ok := responses[key]; ok {
			return v, nil
		}
		return "", errors.New("unexpected git call: " + key)
	}
}

func TestDetectRepo(t *testing.T) {
	originLines := "origin\thttps://github.com/owner/origin.git (fetch)\norigin\thttps://github.com/owner/origin.git (push)\n"
	bothLines := originLines + "fork\tgit@github.com:someone/fork.git (fetch)\nfork\tgit@github.com:someone/fork.git (push)\n"
	upstream := "upstream\thttps://github.com/owner/repo.git (fetch)\nupstream\thttps://github.com/owner/repo.git (push)\n"
	noRemote := "git@gitlab.com:owner/repo.git"

	cases := []struct {
		name    string
		remotes string
		want    string
		source  string
		err     error
	}{
		{"origin preferred", bothLines, "owner/origin", "origin", nil},
		{"upstream fallback", upstream, "owner/repo", "upstream", nil},
		{"single github remote", "mine\thttps://github.com/me/project.git (fetch)\n", "me/project", "only GitHub remote", nil},
		{"no github remote", "", "", "gitlab", nil},
	}
	// Replace the "no github remote" case with the gitlab URL variant.
	cases[3] = struct {
		name    string
		remotes string
		want    string
		source  string
		err     error
	}{"no github remote", "mine\t" + noRemote + " (fetch)\n", "", "", ErrNoGitHubRemote}

	for _, tc := range cases {
		run := fakeGit(t, map[string]string{"remote -v": tc.remotes})
		repo, source, err := DetectRepo(context.Background(), ".", run)
		if tc.err != nil {
			if !errors.Is(err, tc.err) {
				t.Fatalf("%s: err = %v, want %v", tc.name, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: unexpected error %v", tc.name, err)
		}
		if repo.String() != tc.want || source != tc.source {
			t.Fatalf("%s: got %s (%s), want %s (%s)", tc.name, repo, source, tc.want, tc.source)
		}
	}
}

func TestDetectRepoAmbiguous(t *testing.T) {
	remotes := "a\thttps://github.com/a/one.git (fetch)\nb\thttps://github.com/b/two.git (fetch)\n"
	run := fakeGit(t, map[string]string{"remote -v": remotes})
	_, _, err := DetectRepo(context.Background(), ".", run)
	if !errors.Is(err, ErrAmbiguousRepo) {
		t.Fatalf("err = %v, want ErrAmbiguousRepo", err)
	}
}

func TestDetectRepoGitMissing(t *testing.T) {
	run := func(context.Context, string, ...string) (string, error) {
		return "", errors.New("exec: git not found")
	}
	_, _, err := DetectRepo(context.Background(), ".", run)
	if !errors.Is(err, ErrGitUnavailable) {
		t.Fatalf("err = %v, want ErrGitUnavailable", err)
	}
}

func TestResolveCommit(t *testing.T) {
	const sha = "abcdef0123456789abcdef0123456789abcdef01"
	run := fakeGit(t, map[string]string{
		"rev-parse HEAD":                   sha + "\n",
		"rev-parse --verify main^{commit}": sha + "\n",
	})
	got, err := ResolveCommit(context.Background(), ".", "", run)
	if err != nil || got != sha {
		t.Fatalf("HEAD: got %q err %v", got, err)
	}
	got, err = ResolveCommit(context.Background(), ".", "main", run)
	if err != nil || got != sha {
		t.Fatalf("main: got %q err %v", got, err)
	}

	literal := strings.Repeat("a", 40)
	got, err = ResolveCommit(context.Background(), ".", literal, run)
	if err != nil || got != literal {
		t.Fatalf("literal sha: got %q err %v", got, err)
	}
	if _, err = ResolveCommit(context.Background(), ".", "not-a-ref", run); err == nil {
		t.Fatal("expected error for unresolvable revision")
	}
}

func TestCurrentBranch(t *testing.T) {
	run := fakeGit(t, map[string]string{
		"rev-parse --abbrev-ref HEAD": "feature/x\n",
	})
	if b, err := CurrentBranch(context.Background(), ".", run); err != nil || b != "feature/x" {
		t.Fatalf("got %q err %v", b, err)
	}
	detached := fakeGit(t, map[string]string{"rev-parse --abbrev-ref HEAD": "HEAD\n"})
	if b, err := CurrentBranch(context.Background(), ".", detached); err != nil || b != "" {
		t.Fatalf("detached: got %q err %v", b, err)
	}
}

func TestParseRepoSpec(t *testing.T) {
	repo, err := ParseRepoSpec("owner/repo")
	if err != nil || repo.String() != "owner/repo" {
		t.Fatalf("got %v err %v", repo, err)
	}
	for _, bad := range []string{"owner", "a/b/c", "", "owner/"} {
		if _, err := ParseRepoSpec(bad); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
}
