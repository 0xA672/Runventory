package report

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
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
	printf("repository: %s\n", oneLine(r.Repository))
	printf("branch: %s\n", orDash(oneLine(r.Branch)))
	printf("commit: %s\n", orDash(oneLine(r.Commit)))
	printf("workflow: %s\n", orDash(oneLine(r.Workflow)))
	if r.WorkflowPath != "" {
		printf("workflow_path: %s\n", oneLine(r.WorkflowPath))
	}
	printf("event: %s\n", orDash(oneLine(r.Event)))
	printf("run_id: %d\n", r.RunID)
	printf("run_number: %d\n", r.RunNumber)
	printf("attempt: %d\n", r.Attempt)
	if r.URL != "" {
		printf("url: %s\n", oneLine(r.URL))
	}

	printf("\n## Conclusion\n\n")
	printf("conclusion: %s\n", oneLine(r.Conclusion))
	printf("retrieval: %s (%d / %d jobs)\n", oneLine(r.Retrieval.Status), r.Retrieval.RetrievedJobs, r.Retrieval.TotalJobs)

	if failed := r.FailedJobs(); len(failed) > 0 {
		printf("\n## Failed jobs\n\n")
		for _, j := range failed {
			printf("### %s\n\n", oneLine(j.Name))
			printf("job_id: %d\n", j.ID)
			printf("conclusion: %s\n", oneLine(j.Conclusion))
			printf("log: %s (%s, %d lines)\n", oneLine(jobLogRef(j)), oneLine(j.LogStatus), j.LogLines)
			if len(j.FailedSteps) > 0 {
				printf("failed_steps:\n")
				for _, s := range j.FailedSteps {
					printf("- %s\n", oneLine(s))
				}
			}
			if j.LogReason != "" {
				printf("note: %s\n", oneLine(j.LogReason))
			}
			printf("\n")
		}
	} else {
		printf("\n## Failed jobs\n\nnone\n")
	}

	if findings := r.Findings(); len(findings) > 0 {
		printf("\n## Findings (heuristic, not exhaustive)\n\n")
		for _, f := range findings {
			printf("### %s line %d (%s)\n\n", oneLine(f.Job), f.Line, oneLine(f.Kind))
			printf("text: %s\n", stripControl(f.Text))
			printf("source: %s\n", orDash(oneLine(f.Source)))
			printf("job: %s\n", oneLine(f.Job))
			printf("location: line %d\n\n", f.Line)
		}
	}

	printf("\n## Logs\n\n")
	for _, j := range r.Jobs {
		if j.LogStatus == "missing" || j.LogStatus == "failed" {
			printf("- %s: UNAVAILABLE — %s\n", oneLine(j.Name), orDash(oneLine(j.LogReason)))
			continue
		}
		printf("- %s: %s (%s, %d bytes, %d lines)\n", oneLine(j.Name), oneLine(jobLogRef(j)), oneLine(j.LogStatus), j.LogBytes, j.LogLines)
	}

	printf("\n## Retrieval completeness\n\n")
	printf("status: %s\n", oneLine(r.Retrieval.Status))
	printf("retrieved: %d / %d\n", r.Retrieval.RetrievedJobs, r.Retrieval.TotalJobs)
	if len(r.Warnings) > 0 {
		printf("missing_or_failed:\n")
		for _, warn := range r.Warnings {
			printf("- %s\n", oneLine(warn))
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
			fmt.Fprintf(&b, "- **%s** (%s)\n", mdEscape(j.Name), mdEscape(j.Conclusion))
			if len(j.FailedSteps) == 0 {
				b.WriteString("  - (no step conclusion recorded)\n")
			}
			for _, s := range j.FailedSteps {
				fmt.Fprintf(&b, "  - step: %s\n", mdEscape(s))
			}
			if j.LogReason != "" {
				fmt.Fprintf(&b, "  - note: %s\n", mdEscape(j.LogReason))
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
	s = stripControl(s)
	s = strings.ReplaceAll(s, "`", "'")
	s = strings.ReplaceAll(s, "|", "\\|")
	return s
}

// stripControl replaces newlines and tabs with spaces and drops other C0/C1
// control characters. Job names come from user-authored workflow YAML, so they
// can carry ANSI escapes or fake section markers into derived artifacts.
func stripControl(s string) string {
	var b strings.Builder
	changed := false
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			b.WriteByte(' ')
			changed = true
		case r < 0x20 || (r >= 0x7f && r < 0xa0):
			changed = true
		default:
			b.WriteRune(r)
		}
	}
	if !changed {
		return s
	}
	return b.String()
}

// OneLine makes a user-authored value safe for a single-line output field. Job
// names come from workflow YAML, so log headers and `job:line:` prefixes use the
// same sanitizer as the report layer: a newline in a name must not be able to
// forge a header or a match line in captured output.
func OneLine(s string) string { return oneLine(s) }

// oneLine makes a value safe for a single-line report field or log header.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(stripControl(s)), " ")
	const max = 200
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max]) + "…"
}
