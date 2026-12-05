// Package report turns retrieval results into terminal, JSON, Markdown and
// agent-oriented output.
package report

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/0xA672/rnv/internal/discovery"
	"github.com/0xA672/rnv/internal/github"
	"github.com/0xA672/rnv/internal/inspection"
	"github.com/0xA672/rnv/internal/lifecycle"
	"github.com/0xA672/rnv/internal/retrieval"
)

// SchemaVersion identifies the metadata.json layout.
const SchemaVersion = 1

// ToolName is recorded in generated reports.
const ToolName = "rnv"

// LogStatus describes whether a job log is part of a report. These are the
// values a report's job entry carries; the per-job retrieval outcome lives in
// [retrieval.State], and the two are related but distinct: LogStatus is a
// report-layer label, retrieval.State is a retrieval-layer outcome.
type LogStatus string

const (
	// LogStatusComplete means the full log was retrieved.
	LogStatusComplete LogStatus = "complete"
	// LogStatusPartial means some log content was retrieved.
	LogStatusPartial LogStatus = "partial"
	// LogStatusMissing means the server has no log for the job.
	LogStatusMissing LogStatus = "missing"
	// LogStatusFailed means retrieval was attempted and failed.
	LogStatusFailed LogStatus = "failed"
	// LogStatusNotRetrieved means retrieval was not attempted for this job.
	LogStatusNotRetrieved LogStatus = "not-retrieved"
)

// RetrievalStatus is the overall retrieval outcome for a report.
type RetrievalStatusValue string

const (
	// RetrievalComplete means every job log was fully retrieved.
	RetrievalComplete RetrievalStatusValue = "complete"
	// RetrievalPartial means some logs were retrieved but not all.
	RetrievalPartial RetrievalStatusValue = "partial"
	// RetrievalFailed means no logs could be retrieved.
	RetrievalFailed RetrievalStatusValue = "failed"
	// RetrievalNotAttempted means log retrieval was not run.
	RetrievalNotAttempted RetrievalStatusValue = "not-attempted"
)

// RetrievalStatus is the completeness block of a report.
type RetrievalStatus struct {
	Status        string `json:"status"`
	RetrievedJobs int    `json:"retrieved_jobs"`
	TotalJobs     int    `json:"total_jobs"`
}

// Step is one job step.
type Step struct {
	Number     int    `json:"number"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

// Finding is a derived hint pointing at an original log location.
type Finding struct {
	Job    string `json:"job"`
	Kind   string `json:"kind"`
	Line   int    `json:"line"`
	Text   string `json:"text"`
	Source string `json:"source,omitempty"`
}

// Job is one job in a report.
type Job struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Status      string `json:"status"`
	Conclusion  string `json:"conclusion"`
	StartedAt   string `json:"started_at,omitempty"`
	CompletedAt string `json:"completed_at,omitempty"`
	LogStatus   string `json:"log_status"`
	LogFile     string `json:"log_file,omitempty"`
	LogBytes    int64  `json:"log_bytes"`
	LogLines    int    `json:"log_lines"`
	LogReason   string `json:"log_reason,omitempty"`
	LogCached   bool   `json:"log_cached"`
	// LogRetrievedAt is when the log content was retrieved (RFC3339). It makes
	// the staleness of a cached or negatively-cached result visible, so a miss
	// served from the negative cache can be aged at a glance.
	LogRetrievedAt string    `json:"log_retrieved_at,omitempty"`
	Steps          []Step    `json:"steps,omitempty"`
	FailedSteps    []string  `json:"failed_steps,omitempty"`
	Findings       []Finding `json:"findings,omitempty"`
}

// Failed reports whether the job conclusion is unsuccessful.
func (j Job) Failed() bool { return lifecycle.Conclusion(j.Conclusion).Failed() }

// Report is the complete description of one run attempt.
type Report struct {
	SchemaVersion    int             `json:"schema_version"`
	GeneratedAt      string          `json:"generated_at"`
	Tool             string          `json:"tool"`
	Repository       string          `json:"repository"`
	RepositorySource string          `json:"repository_source,omitempty"`
	Branch           string          `json:"branch"`
	Commit           string          `json:"commit"`
	Event            string          `json:"event"`
	WorkflowID       int64           `json:"workflow_id"`
	Workflow         string          `json:"workflow"`
	WorkflowPath     string          `json:"workflow_path,omitempty"`
	RunID            int64           `json:"run_id"`
	RunNumber        int64           `json:"run_number"`
	Attempt          int             `json:"attempt"`
	Status           string          `json:"status"`
	Conclusion       string          `json:"conclusion"`
	CreatedAt        string          `json:"created_at,omitempty"`
	RunStartedAt     string          `json:"run_started_at,omitempty"`
	UpdatedAt        string          `json:"updated_at,omitempty"`
	URL              string          `json:"url,omitempty"`
	SelectionReason  string          `json:"selection_reason,omitempty"`
	Retrieval        RetrievalStatus `json:"retrieval"`
	Jobs             []Job           `json:"jobs"`
	Warnings         []string        `json:"warnings,omitempty"`
}

// Input collects everything needed to build a report.
type Input struct {
	Resolved discovery.Resolved
	Jobs     []github.Job
	Results  []retrieval.JobResult
	Findings map[int64][]inspection.Finding
	// TruncatedLines maps job IDs to the number of lines that exceeded the scan
	// line limit and were matched on a prefix only, so a "no errors" conclusion
	// can be qualified rather than implying a clean log.
	TruncatedLines map[int64]int
	// LogFiles maps job IDs to report-relative log paths, when exported.
	LogFiles map[int64]string
	Now      time.Time
}

// Build assembles a report. Findings are attached per job with their source.
func Build(in Input) *Report {
	run := in.Resolved.Selection.Run
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	r := &Report{
		SchemaVersion:    SchemaVersion,
		GeneratedAt:      now.UTC().Format(time.RFC3339),
		Tool:             ToolName,
		Repository:       in.Resolved.Repo.String(),
		RepositorySource: in.Resolved.RepoSource,
		Branch:           run.HeadBranch,
		Commit:           run.HeadSHA,
		Event:            run.Event,
		WorkflowID:       run.WorkflowID,
		Workflow:         run.WorkflowLabel(),
		WorkflowPath:     run.Path,
		RunID:            run.ID,
		RunNumber:        run.RunNumber,
		Attempt:          run.Attempt,
		Status:           string(run.Status),
		Conclusion:       orUnknown(string(run.Conclusion)),
		CreatedAt:        rfc3339(run.CreatedAt),
		RunStartedAt:     rfc3339(run.RunStartedAt),
		UpdatedAt:        rfc3339(run.UpdatedAt),
		URL:              run.HTMLURL,
		SelectionReason:  in.Resolved.Selection.Reason,
	}

	results := make(map[int64]retrieval.JobResult, len(in.Results))
	for _, res := range in.Results {
		results[res.Job.ID] = res
	}
	retrieved := 0
	for _, gj := range in.Jobs {
		j := Job{
			ID:          gj.ID,
			Name:        gj.Name,
			Status:      string(gj.Status),
			Conclusion:  orUnknown(string(gj.Conclusion)),
			StartedAt:   rfc3339Ptr(gj.StartedAt),
			CompletedAt: rfc3339Ptr(gj.CompletedAt),
			LogStatus:   string(LogStatusNotRetrieved),
		}
		for _, st := range gj.Steps {
			j.Steps = append(j.Steps, Step{
				Number: st.Number, Name: st.Name, Status: string(st.Status), Conclusion: orUnknown(string(st.Conclusion)),
			})
		}
		if fs := gj.FailedSteps(); len(fs) > 0 {
			for _, st := range fs {
				j.FailedSteps = append(j.FailedSteps, st.Name)
			}
		}
		if res, ok := results[gj.ID]; ok {
			j.LogStatus = string(res.State)
			j.LogBytes = res.Bytes
			j.LogLines = res.Lines
			j.LogReason = res.Reason
			j.LogCached = res.FromCache
			j.LogRetrievedAt = rfc3339(res.RetrievedAt)
			if res.State.Retrieved() {
				retrieved++
			}
		}
		if path, ok := in.LogFiles[gj.ID]; ok {
			j.LogFile = path
		}
		for _, f := range in.Findings[gj.ID] {
			finding := Finding{Job: gj.Name, Kind: f.Kind, Line: f.Line, Text: f.Text}
			if j.LogFile != "" {
				finding.Source = j.LogFile
			}
			j.Findings = append(j.Findings, finding)
		}
		// A scan that truncated over-long lines could have missed errors past the
		// prefix; surface that so a "no findings" job is not read as a clean log.
		if n := in.TruncatedLines[gj.ID]; n > 0 {
			r.Warnings = append(r.Warnings, fmt.Sprintf(
				"%s: %d line(s) longer than %d bytes were evaluated on a prefix only; errors past the prefix are not found",
				gj.Name, n, inspection.DefaultMaxLineBytes))
		}
		r.Jobs = append(r.Jobs, j)
	}

	if in.Results != nil {
		r.Retrieval = RetrievalStatus{Status: string(overallState(in.Results)), RetrievedJobs: retrieved, TotalJobs: len(in.Jobs)}
		for _, res := range in.Results {
			if res.State == retrieval.Missing || res.State == retrieval.Failed {
				r.Warnings = append(r.Warnings, res.Job.Name+": "+res.Reason)
			}
		}
	} else {
		r.Retrieval = RetrievalStatus{Status: string(RetrievalNotAttempted), TotalJobs: len(in.Jobs)}
	}
	return r
}

// overallState derives the aggregate retrieval status. It delegates to
// retrieval.OverallState so the report and the retrieval layer agree.
func overallState(results []retrieval.JobResult) retrieval.State {
	return retrieval.OverallState(results)
}

func orUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return "unknown"
	}
	return s
}

func rfc3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func rfc3339Ptr(t *time.Time) string {
	if t == nil {
		return ""
	}
	return rfc3339(*t)
}

// JSON renders the report as indented JSON.
func (r *Report) JSON() ([]byte, error) {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// FailedJobs returns jobs with an unsuccessful conclusion.
func (r *Report) FailedJobs() []Job {
	var out []Job
	for _, j := range r.Jobs {
		if j.Failed() {
			out = append(out, j)
		}
	}
	return out
}

// Findings returns every finding with its job context.
func (r *Report) Findings() []Finding {
	var out []Finding
	for _, j := range r.Jobs {
		out = append(out, j.Findings...)
	}
	return out
}

// Complete reports whether every job log was retrieved.
func (r *Report) Complete() bool { return r.Retrieval.Status == string(RetrievalComplete) }
