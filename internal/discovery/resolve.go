package discovery

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/runventory/rnv/internal/github"
)

// Request describes what to resolve, from flags and the working directory.
type Request struct {
	Dir          string
	RepoOverride string
	Branch       string
	Commit       string
	Workflow     string
	Event        string
	Failed       bool
	RunID        int64
	Attempt      int
	PageLimit    int
}

// Resolved is the outcome of discovery.
type Resolved struct {
	Repo       github.Repo
	RepoSource string
	Branch     string
	Commit     string
	Local      bool
	Selection  Selection
}

// Resolve discovers the repository, resolves the target commit and selects the
// run. Git context is used only when it is available; every step degrades to an
// explicit error rather than an unrelated substitute.
func Resolve(ctx context.Context, c *github.Client, req Request, run GitRunner) (Resolved, error) {
	var out Resolved
	if req.RepoOverride != "" {
		repo, err := ParseRepoSpec(req.RepoOverride)
		if err != nil {
			return out, err
		}
		out.Repo = repo
		out.RepoSource = "--repo"
	} else {
		if run == nil {
			return out, errors.New("no repository: pass --repo owner/name")
		}
		repo, source, err := DetectRepo(ctx, req.Dir, run)
		if err != nil {
			return out, err
		}
		out.Repo = repo
		out.RepoSource = source
		out.Local = true
	}

	// Local git context is best effort: --repo may point at another repository.
	var localBranch, localCommit string
	if run != nil && req.Dir != "" {
		if b, err := CurrentBranch(ctx, req.Dir, run); err == nil {
			localBranch = b
		}
		if sha, err := ResolveCommit(ctx, req.Dir, "HEAD", run); err == nil {
			localCommit = sha
		}
		out.Local = out.Local || localCommit != ""
	}
	// A foreign repository has no meaningful local branch or commit.
	if req.RepoOverride != "" && req.Commit == "" && req.Branch == "" {
		localBranch, localCommit = "", ""
	}

	if req.RunID != 0 {
		r, err := c.GetRun(ctx, out.Repo, req.RunID, req.Attempt)
		if err != nil {
			return out, err
		}
		out.Selection = Selection{Run: r, Reason: "explicit run ID"}
		out.Branch, out.Commit = r.HeadBranch, r.HeadSHA
		return out, nil
	}

	commit := req.Commit
	branch := req.Branch
	if commit == "" {
		commit = localCommit
		if branch == "" {
			branch = localBranch
		}
	}
	if commit != "" {
		resolved, err := ResolveCommit(ctx, req.Dir, commit, run)
		if err == nil {
			commit = resolved
		} else if !looksLikeSHA(commit) {
			return out, err
		}
		commit = strings.ToLower(commit)
	}

	runs, err := c.ListRuns(ctx, out.Repo, github.RunFilter{
		Branch: branch, Event: req.Event, HeadSHA: commit,
		Workflow: req.Workflow, PageLimit: req.PageLimit,
	})
	if err != nil {
		return out, err
	}
	sel, err := SelectRun(runs, SelectOptions{
		Commit: commit, Branch: branch, Event: req.Event, Workflow: req.Workflow, Failed: req.Failed,
	})
	if err != nil {
		var nre *NoRunError
		if errors.As(err, &nre) {
			nre.Repo = out.Repo
		}
		return out, err
	}
	if req.Attempt > 0 && req.Attempt != sel.Run.Attempt {
		r, getErr := c.GetRun(ctx, out.Repo, sel.Run.ID, req.Attempt)
		if getErr != nil {
			return out, getErr
		}
		sel.Run = r
	}
	out.Selection = sel
	out.Branch, out.Commit = sel.Run.HeadBranch, sel.Run.HeadSHA
	return out, nil
}

// ParseRepoSpec parses an explicit owner/name selection.
func ParseRepoSpec(spec string) (github.Repo, error) {
	spec = strings.TrimSpace(spec)
	spec = strings.TrimSuffix(strings.TrimRight(spec, "/"), ".git")
	parts := strings.Split(spec, "/")
	if len(parts) != 2 {
		return github.Repo{}, fmt.Errorf("--repo must be owner/name, got %q", spec)
	}
	repo := github.Repo{Owner: parts[0], Name: parts[1]}
	if err := repo.Validate(); err != nil {
		return github.Repo{}, err
	}
	return repo, nil
}
