// Package github implements the GitHub REST API surface Runventory needs:
// workflow run discovery, job inspection and job log download.
package github

import (
	"fmt"
	"strings"
	"time"

	"github.com/0xA672/rnv/internal/lifecycle"
)

// Repo identifies a GitHub repository.
type Repo struct {
	Owner string
	Name  string
}

func (r Repo) String() string { return r.Owner + "/" + r.Name }

// Validate reports whether the repository identity is usable in a URL path.
func (r Repo) Validate() error {
	if r.Owner == "" || r.Name == "" {
		return fmt.Errorf("repository must be owner/name, got %q", r.String())
	}
	for _, s := range []string{r.Owner, r.Name} {
		if strings.ContainsAny(s, "/ \t\n") {
			return fmt.Errorf("invalid repository name %q", s)
		}
		// PathEscape leaves dots alone, so "." and ".." would traverse at a
		// proxy even though they are escaped.
		if s == "." || s == ".." || strings.HasPrefix(s, ".") {
			return fmt.Errorf("invalid repository name %q", s)
		}
	}
	return nil
}

// Run is a workflow run. Attempt identifies which attempt of the run the
// metadata describes.
type Run struct {
	ID           int64                `json:"id"`
	RunNumber    int64                `json:"run_number"`
	Attempt      int                  `json:"run_attempt"`
	WorkflowID   int64                `json:"workflow_id"`
	Name         string               `json:"name"`
	Path         string               `json:"path"`
	HeadSHA      string               `json:"head_sha"`
	HeadBranch   string               `json:"head_branch"`
	Event        string               `json:"event"`
	Status       lifecycle.Status     `json:"status"`
	Conclusion   lifecycle.Conclusion `json:"conclusion"`
	CreatedAt    time.Time            `json:"created_at"`
	UpdatedAt    time.Time            `json:"updated_at"`
	RunStartedAt time.Time            `json:"run_started_at"`
	HTMLURL      string               `json:"html_url"`
}

// Complete reports whether the run finished executing.
func (r Run) Complete() bool { return r.Status.Complete() }

// WorkflowLabel is the most specific human label available for the workflow.
func (r Run) WorkflowLabel() string {
	if r.Name != "" {
		return r.Name
	}
	if r.Path != "" {
		return r.Path[strings.LastIndex(r.Path, "/")+1:]
	}
	return fmt.Sprintf("workflow %d", r.WorkflowID)
}

// ShortSHA returns the abbreviated commit hash.
func (r Run) ShortSHA() string {
	if len(r.HeadSHA) > 7 {
		return r.HeadSHA[:7]
	}
	return r.HeadSHA
}

// Step is one step inside a job.
type Step struct {
	Number      int                  `json:"number"`
	Name        string               `json:"name"`
	Status      lifecycle.Status     `json:"status"`
	Conclusion  lifecycle.Conclusion `json:"conclusion"`
	StartedAt   *time.Time           `json:"started_at"`
	CompletedAt *time.Time           `json:"completed_at"`
}

// Failed reports whether the step did not succeed.
func (s Step) Failed() bool { return s.Conclusion.Failed() }

// Job is one job of a workflow run attempt.
type Job struct {
	ID          int64                `json:"id"`
	RunID       int64                `json:"run_id"`
	RunAttempt  int                  `json:"run_attempt"`
	Name        string               `json:"name"`
	Status      lifecycle.Status     `json:"status"`
	Conclusion  lifecycle.Conclusion `json:"conclusion"`
	StartedAt   *time.Time           `json:"started_at"`
	CompletedAt *time.Time           `json:"completed_at"`
	Steps       []Step               `json:"steps"`
}

// Failed reports whether the job did not succeed.
func (j Job) Failed() bool { return j.Conclusion.Failed() }

// FailedSteps returns the failed steps in declaration order.
func (j Job) FailedSteps() []Step {
	var out []Step
	for _, s := range j.Steps {
		if s.Failed() {
			out = append(out, s)
		}
	}
	return out
}

// Complete reports whether the job finished executing.
func (j Job) Complete() bool { return j.Status.Complete() }

type runsPage struct {
	TotalCount   int   `json:"total_count"`
	WorkflowRuns []Run `json:"workflow_runs"`
}

type jobsPage struct {
	TotalCount int   `json:"total_count"`
	Jobs       []Job `json:"jobs"`
}
