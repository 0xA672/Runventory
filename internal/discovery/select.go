package discovery

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/runventory/rnv/internal/github"
)

// ErrNoMatchingRun means no run satisfies the requested filters.
var ErrNoMatchingRun = errors.New("no matching workflow run")

// ErrAmbiguousRun means several runs are equally relevant.
var ErrAmbiguousRun = errors.New("multiple equally relevant workflow runs")

// NoRunError reports why no run matched.
type NoRunError struct {
	Repo     github.Repo
	Branch   string
	Commit   string
	Workflow string
	Event    string
	Failed   bool
}

func (e *NoRunError) Error() string {
	var b strings.Builder
	b.WriteString("no workflow run found in ")
	b.WriteString(e.Repo.String())
	var filters []string
	if e.Commit != "" {
		filters = append(filters, "commit "+shortSHA(e.Commit))
	}
	if e.Branch != "" {
		filters = append(filters, "branch "+e.Branch)
	}
	if e.Workflow != "" {
		filters = append(filters, "workflow "+e.Workflow)
	}
	if e.Event != "" {
		filters = append(filters, "event "+e.Event)
	}
	if e.Failed {
		filters = append(filters, "conclusion failure")
	}
	if len(filters) > 0 {
		b.WriteString(" matching ")
		b.WriteString(strings.Join(filters, ", "))
	}
	return b.String()
}

func (e *NoRunError) Is(target error) bool { return target == ErrNoMatchingRun }

// AmbiguousRunError carries the competing candidates.
type AmbiguousRunError struct {
	Candidates []github.Run
}

func (e *AmbiguousRunError) Error() string {
	var b strings.Builder
	b.WriteString("multiple equally relevant runs; pass a run ID to disambiguate:")
	for _, r := range e.Candidates {
		fmt.Fprintf(&b, "\n  %d  %s  %s  %s", r.ID, r.WorkflowLabel(), r.ShortSHA(), r.Conclusion)
	}
	return b.String()
}

func (e *AmbiguousRunError) Is(target error) bool { return target == ErrAmbiguousRun }

// SelectOptions are the run selection criteria from the command line.
type SelectOptions struct {
	Commit   string
	Branch   string
	Event    string
	Workflow string
	Failed   bool
}

// Selection is the chosen run together with why it was chosen.
type Selection struct {
	Run        github.Run
	Reason     string
	Candidates []github.Run
}

// SelectRun applies the documented selection policy to runs already filtered
// server-side:
//
//  1. restrict to runs matching every supplied filter,
//  2. require an exact commit match when a commit is requested,
//  3. prefer the most recent run by creation time,
//  4. refuse to guess when runs are tied.
func SelectRun(runs []github.Run, opt SelectOptions) (Selection, error) {
	matched := make([]github.Run, 0, len(runs))
	for _, r := range runs {
		if opt.Branch != "" && r.HeadBranch != opt.Branch {
			continue
		}
		if opt.Event != "" && r.Event != opt.Event {
			continue
		}
		if opt.Workflow != "" && !workflowMatches(r, opt.Workflow) {
			continue
		}
		if opt.Commit != "" && !shaMatches(r.HeadSHA, opt.Commit) {
			continue
		}
		if opt.Failed && !runFailed(r) {
			continue
		}
		matched = append(matched, r)
	}
	if len(matched) == 0 {
		return Selection{}, &NoRunError{
			Branch: opt.Branch, Commit: opt.Commit, Event: opt.Event,
			Workflow: opt.Workflow, Failed: opt.Failed,
		}
	}
	sort.SliceStable(matched, func(i, j int) bool {
		if matched[i].CreatedAt.Equal(matched[j].CreatedAt) {
			return matched[i].ID > matched[j].ID
		}
		return matched[i].CreatedAt.After(matched[j].CreatedAt)
	})
	best := matched[0]
	var ties []github.Run
	for _, r := range matched[1:] {
		if r.ID != best.ID && r.CreatedAt.Equal(best.CreatedAt) {
			ties = append(ties, r)
		}
	}
	if len(ties) > 0 {
		candidates := append([]github.Run{best}, ties...)
		sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].ID > candidates[j].ID })
		return Selection{}, &AmbiguousRunError{Candidates: candidates}
	}

	reason := "most recent run"
	switch {
	case opt.Failed && opt.Commit != "":
		reason = "most recent failed run for commit " + shortSHA(opt.Commit)
	case opt.Failed:
		reason = "most recent failed run"
	case opt.Commit != "":
		reason = "most recent run for commit " + shortSHA(opt.Commit)
	}
	if opt.Branch != "" {
		reason += " on branch " + opt.Branch
	}
	if opt.Workflow != "" {
		reason += " of workflow " + opt.Workflow
	}
	return Selection{Run: best, Reason: reason, Candidates: matched}, nil
}

func runFailed(r github.Run) bool {
	return r.Conclusion == "failure" || r.Conclusion == "timed_out" || r.Conclusion == "startup_failure"
}

func shaMatches(runSHA, want string) bool {
	runSHA = strings.ToLower(strings.TrimSpace(runSHA))
	want = strings.ToLower(strings.TrimSpace(want))
	if runSHA == "" || want == "" {
		return false
	}
	if runSHA == want {
		return true
	}
	// A short commit is a match when it prefixes the full SHA.
	return len(want) < len(runSHA) && strings.HasPrefix(runSHA, want)
}

func workflowMatches(r github.Run, want string) bool {
	want = strings.TrimSpace(want)
	if want == "" {
		return true
	}
	if strings.EqualFold(r.Name, want) || strings.EqualFold(r.Path, want) {
		return true
	}
	base := r.Path
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	return strings.EqualFold(base, want)
}

// JobFilter narrows the jobs of a run.
type JobFilter struct {
	// Name matches a job by exact name (case-insensitive) or numeric ID.
	Name string
	// FailedOnly keeps jobs whose conclusion is unsuccessful.
	FailedOnly bool
}

// ErrNoMatchingJob means no job satisfies the filter.
var ErrNoMatchingJob = errors.New("no matching job")

// JobNotFoundError lists the available jobs.
type JobNotFoundError struct {
	Want string
	Jobs []github.Job
}

func (e *JobNotFoundError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "no job named %q; available jobs:", e.Want)
	for _, j := range e.Jobs {
		fmt.Fprintf(&b, "\n  %s", j.Name)
	}
	return b.String()
}

func (e *JobNotFoundError) Is(target error) bool { return target == ErrNoMatchingJob }

// AmbiguousJobError means several jobs share the requested name.
type AmbiguousJobError struct{ Jobs []github.Job }

func (e *AmbiguousJobError) Error() string {
	var b strings.Builder
	b.WriteString("several jobs match; select by ID:")
	for _, j := range e.Jobs {
		fmt.Fprintf(&b, "\n  %d  %s", j.ID, j.Name)
	}
	return b.String()
}

// SelectJobs filters jobs, preserving API order. An empty filter returns all.
func SelectJobs(jobs []github.Job, f JobFilter) ([]github.Job, error) {
	want := strings.TrimSpace(f.Name)
	out := make([]github.Job, 0, len(jobs))
	matchedName := make([]github.Job, 0, 1)
	for _, j := range jobs {
		if f.FailedOnly && !j.Failed() {
			continue
		}
		if want != "" && !jobNameMatches(j, want) {
			continue
		}
		out = append(out, j)
		if want != "" {
			matchedName = append(matchedName, j)
		}
	}
	if want != "" {
		if len(matchedName) == 0 {
			return nil, &JobNotFoundError{Want: want, Jobs: jobs}
		}
		if len(matchedName) > 1 {
			return nil, &AmbiguousJobError{Jobs: matchedName}
		}
	}
	return out, nil
}

func jobNameMatches(j github.Job, want string) bool {
	if strings.EqualFold(j.Name, want) {
		return true
	}
	if id, err := strconv.ParseInt(want, 10, 64); err == nil && id == j.ID {
		return true
	}
	return false
}
