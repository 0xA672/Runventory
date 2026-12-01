package report

import (
	"fmt"
	"io"
	"strings"
)

// jobLogRef describes where a job log lives for evidence references.
func jobLogRef(j Job) string {
	if j.LogFile != "" {
		return j.LogFile
	}
	if j.LogStatus == "not-retrieved" {
		return "(not retrieved)"
	}
	return "(cached locally, not exported)"
}

// WriteLLM writes an agent-oriented report: identity first, then failures,
// then evidence references, then completeness.
func (r *Report) WriteLLM(w io.Writer) {
	printf := func(format string, args ...any) { fmt.Fprintf(w, format, args...) }

	printf("# CI run evidence\n\n")

	printf("## Identity\n\n")
	printf("repository: %s\n", r.Repository)
	printf("branch: %s\n", orDash(r.Branch))
	printf("commit: %s\n", orDash(r.Commit))
	printf("workflow: %s\n", orDash(r.Workflow))
	if r.WorkflowPath != "" {
		printf("workflow_path: %s\n", r.WorkflowPath)
	}
	printf("event: %s\n", orDash(r.Event))
	printf("run_id: %d\n", r.RunID)
	printf("run_number: %d\n", r.RunNumber)
	printf("attempt: %d\n", r.Attempt)
	if r.URL != "" {
		printf("url: %s\n", r.URL)
	}

	printf("\n## Conclusion\n\n")
	printf("conclusion: %s\n", r.Conclusion)
	printf("retrieval: %s (%d / %d jobs)\n", r.Retrieval.Status, r.Retrieval.RetrievedJobs, r.Retrieval.TotalJobs)

	if failed := r.FailedJobs(); len(failed) > 0 {
		printf("\n## Failed jobs\n\n")
		for _, j := range failed {
			printf("### %s\n\n", j.Name)
			printf("job_id: %d\n", j.ID)
			printf("conclusion: %s\n", j.Conclusion)
			printf("log: %s (%s, %d lines)\n", jobLogRef(j), j.LogStatus, j.LogLines)
			if len(j.FailedSteps) > 0 {
				printf("failed_steps:\n")
				for _, s := range j.FailedSteps {
					printf("- %s\n", s)
				}
			}
			if j.LogReason != "" {
				printf("note: %s\n", j.LogReason)
			}
			printf("\n")
		}
	} else {
		printf("\n## Failed jobs\n\nnone\n")
	}

	if findings := r.Findings(); len(findings) > 0 {
		printf("\n## Findings (heuristic, not exhaustive)\n\n")
		for _, f := range findings {
			printf("### %s line %d (%s)\n\n", f.Job, f.Line, f.Kind)
			printf("text: %s\n", f.Text)
			printf("source: %s\n", orDash(f.Source))
			printf("job: %s\n", f.Job)
			printf("location: line %d\n\n", f.Line)
		}
	}

	printf("\n## Logs\n\n")
	for _, j := range r.Jobs {
		if j.LogStatus == "missing" || j.LogStatus == "failed" {
			printf("- %s: UNAVAILABLE — %s\n", j.Name, orDash(j.LogReason))
			continue
		}
		printf("- %s: %s (%s, %d bytes, %d lines)\n", j.Name, jobLogRef(j), j.LogStatus, j.LogBytes, j.LogLines)
	}

	printf("\n## Retrieval completeness\n\n")
	printf("status: %s\n", r.Retrieval.Status)
	printf("retrieved: %d / %d\n", r.Retrieval.RetrievedJobs, r.Retrieval.TotalJobs)
	if len(r.Warnings) > 0 {
		printf("missing_or_failed:\n")
		for _, warn := range r.Warnings {
			printf("- %s\n", warn)
		}
	}
	printf("\nnote: findings are heuristics over original logs and are not an authoritative diagnosis.\n")
	printf("note: original log files are unmodified; treat them as the primary evidence.\n")
}

// Markdown renders summary.md for an exported report.
func (r *Report) Markdown() string {
	var b strings.Builder

	b.WriteString("# Runventory report\n\n")
	b.WriteString("## Run\n\n")
	b.WriteString("| Field | Value |\n|---|---|\n")
	row := func(k, v string) {
		if v == "" {
			v = "-"
		}
		fmt.Fprintf(&b, "| %s | %s |\n", k, mdEscape(v))
	}
	row("Repository", r.Repository)
	row("Branch", r.Branch)
	row("Commit", r.Commit)
	row("Workflow", r.Workflow)
	row("Workflow path", r.WorkflowPath)
	row("Event", r.Event)
	row("Run ID", fmt.Sprintf("%d", r.RunID))
	row("Run number", fmt.Sprintf("%d", r.RunNumber))
	row("Attempt", fmt.Sprintf("%d", r.Attempt))
	row("Status", r.Status)
	row("Conclusion", r.Conclusion)
	row("Created", r.CreatedAt)
	row("URL", r.URL)
	row("Generated", r.GeneratedAt)

	b.WriteString("\n## Jobs\n\n")
	b.WriteString("| Job | Conclusion | Log | Log status | Lines |\n|---|---|---|---|---|\n")
	for _, j := range r.Jobs {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %d |\n",
			mdEscape(j.Name), j.Conclusion, mdEscape(orDash(j.LogFile)), j.LogStatus, j.LogLines)
	}

	if failed := r.FailedJobs(); len(failed) > 0 {
		b.WriteString("\n## Failed jobs and steps\n\n")
		for _, j := range failed {
			fmt.Fprintf(&b, "- **%s** (%s)\n", j.Name, j.Conclusion)
			if len(j.FailedSteps) == 0 {
				b.WriteString("  - (no step conclusion recorded)\n")
			}
			for _, s := range j.FailedSteps {
				fmt.Fprintf(&b, "  - step: %s\n", s)
			}
			if j.LogReason != "" {
				fmt.Fprintf(&b, "  - note: %s\n", j.LogReason)
			}
		}
	}

	if findings := r.Findings(); len(findings) > 0 {
		b.WriteString("\n## Findings (heuristic, not exhaustive)\n\n")
		for _, f := range findings {
			fmt.Fprintf(&b, "- `%s:%d` **%s** — %s\n", mdEscape(f.Job), f.Line, f.Kind, mdEscape(f.Text))
			if f.Source != "" {
				fmt.Fprintf(&b, "  - source: `%s`\n", mdEscape(f.Source))
			}
		}
	}

	b.WriteString("\n## Retrieval\n\n")
	fmt.Fprintf(&b, "- status: **%s**\n", r.Retrieval.Status)
	fmt.Fprintf(&b, "- retrieved jobs: %d / %d\n", r.Retrieval.RetrievedJobs, r.Retrieval.TotalJobs)
	for _, warn := range r.Warnings {
		fmt.Fprintf(&b, "- unavailable: %s\n", warn)
	}
	if r.Retrieval.Status != "complete" {
		b.WriteString("- the run conclusion is independent of retrieval status; some evidence may be missing\n")
	}

	b.WriteString("\n## Evidence\n\n")
	b.WriteString("`jobs/*.log` files are verbatim downloads. `full.log` is a derived concatenation ")
	b.WriteString("with per-job headers and is not authoritative. This summary and `metadata.json` are derived too.\n")

	return b.String()
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func mdEscape(s string) string {
	s = strings.ReplaceAll(s, "`", "'")
	s = strings.ReplaceAll(s, "|", "\\|")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}
