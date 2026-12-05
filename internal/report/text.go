package report

import (
	"fmt"
	"io"
	"strings"

	"github.com/0xA672/rnv/internal/lifecycle"
)

// Style controls terminal decoration. Color never carries meaning on its own.
type Style struct {
	Color bool
}

const (
	ansiReset  = "\x1b[0m"
	ansiBold   = "\x1b[1m"
	ansiDim    = "\x1b[2m"
	ansiRed    = "\x1b[31m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiCyan   = "\x1b[36m"
)

func (s Style) paint(code, text string) string {
	if !s.Color || code == "" {
		return text
	}
	return code + text + ansiReset
}

// Bold, Dim, Good, Bad, Warn and Accent decorate text for the CLI's own output.
// Like every Style method they return the plain text when color is off, so a
// plain or redirected stream stays byte-identical to the uncolored form and
// color never carries meaning on its own.
func (s Style) Bold(text string) string   { return s.paint(ansiBold, text) }
func (s Style) Dim(text string) string    { return s.paint(ansiDim, text) }
func (s Style) Good(text string) string   { return s.paint(ansiGreen, text) }
func (s Style) Bad(text string) string    { return s.paint(ansiRed, text) }
func (s Style) Warn(text string) string   { return s.paint(ansiYellow, text) }
func (s Style) Accent(text string) string { return s.paint(ansiCyan, text) }

// ConclusionLabel maps a conclusion (or status, when unfinished) to a short
// upper-case label that is meaningful without color. It delegates to the
// lifecycle package so every badge, header and transcript agrees on the
// vocabulary.
func ConclusionLabel(conclusion, status string) string {
	return lifecycle.ConclusionLabel(lifecycle.Conclusion(conclusion), lifecycle.Status(status))
}

func labelStyle(label string) string {
	switch label {
	case "PASS":
		return ansiGreen
	case "FAIL":
		return ansiRed
	case "SKIP":
		return ansiDim
	case "CANCEL", "QUEUE", "ACTION":
		return ansiYellow
	default:
		return ansiCyan
	}
}

// StatusBadge renders an aligned, colorized badge for terminal output.
func (s Style) StatusBadge(conclusion, status string) string {
	label := ConclusionLabel(conclusion, status)
	return s.paint(labelStyle(label), fmt.Sprintf("%-7s", label))
}

// WriteText writes the concise terminal summary.
func (r *Report) WriteText(w io.Writer, st Style) {
	printf := func(format string, args ...any) { fmt.Fprintf(w, format, args...) }

	printf("%s\n\n", st.paint(ansiBold, "Runventory"))

	field := func(name, value string) {
		if value == "" {
			value = "-"
		}
		printf("  %-12s %s\n", name+":", value)
	}
	field("Repository", r.Repository)
	field("Branch", r.Branch)
	field("Commit", short(r.Commit))
	workflow := r.Workflow
	if r.WorkflowPath != "" && r.WorkflowPath != r.Workflow {
		workflow += " (" + r.WorkflowPath + ")"
	}
	field("Workflow", workflow)
	runRef := fmt.Sprintf("#%d", r.RunNumber)
	if r.RunNumber == 0 {
		runRef = fmt.Sprintf("id %d", r.RunID)
	} else if r.RunID != 0 {
		runRef = fmt.Sprintf("%s (id %d)", runRef, r.RunID)
	}
	field("Run", runRef)
	field("Attempt", fmt.Sprintf("%d", r.Attempt))
	field("Event", r.Event)
	printf("  %-12s %s\n", "Conclusion:", st.paint(conclusionColor(r.Conclusion), strings.ToUpper(r.Conclusion)))

	if len(r.Jobs) > 0 {
		printf("\n%s\n", st.paint(ansiBold, "Jobs"))
		for _, j := range r.Jobs {
			line := fmt.Sprintf("  %s %s", st.StatusBadge(j.Conclusion, j.Status), j.Name)
			if j.LogStatus != "" && j.LogStatus != string(LogStatusComplete) && j.LogStatus != string(LogStatusNotRetrieved) {
				line += st.paint(ansiDim, " (log "+j.LogStatus+")")
			}
			printf("%s\n", line)
		}
		if summary := jobSummary(r.Jobs); summary != "" {
			printf("  %s\n", st.paint(ansiDim, summary))
		}
	}

	failedSteps := false
	for _, j := range r.Jobs {
		if len(j.FailedSteps) == 0 {
			continue
		}
		if !failedSteps {
			printf("\n%s\n", st.paint(ansiBold, "Failed steps"))
			failedSteps = true
		}
		printf("  %s\n", j.Name)
		for _, s := range j.FailedSteps {
			printf("    %s\n", s)
		}
	}

	if r.Retrieval.Status != "" && r.Retrieval.Status != string(RetrievalNotAttempted) {
		printf("\n%s\n", st.paint(ansiBold, "Logs"))
		printf("  %d / %d available jobs retrieved%s\n", r.Retrieval.RetrievedJobs, r.Retrieval.TotalJobs,
			completenessNote(r))
	}
	for _, warn := range r.Warnings {
		printf("  %s %s\n", st.paint(ansiYellow, "!"), warn)
	}

	if findings := r.Findings(); len(findings) > 0 {
		printf("\n%s\n", st.paint(ansiBold, "Errors (heuristic)"))
		shown := 0
		for _, f := range findings {
			if shown >= 10 {
				printf("  %s\n", st.paint(ansiDim, fmt.Sprintf("… %d more (see `rnv export`)", len(findings)-shown)))
				break
			}
			printf("  %s:%d %s\n", f.Job, f.Line, truncate(f.Text, 120))
			shown++
		}
	}

	printf("\n")
	if len(r.FailedJobs()) > 0 {
		printf("Use `rnv logs --failed` to inspect failures.\n")
	}
	printf("Use `rnv export` to save the complete report.\n")
}

// jobSummary renders the counts worth seeing at a glance, omitting empty
// categories: a green run reads as "3 passed" instead of a row of zeros, and a
// mixed run still shows what went wrong first.
func jobSummary(jobs []Job) string {
	var passed, failed, notRun, other int
	for _, j := range jobs {
		c := lifecycle.Conclusion(j.Conclusion)
		switch {
		case c == lifecycle.ConclusionSuccess:
			// Only a genuine success counts as "passed": skipped jobs never
			// ran, so lumping them in here would flatter the summary.
			passed++
		case c.Failed():
			failed++
		case c == lifecycle.ConclusionCancelled || c == lifecycle.ConclusionSkipped:
			notRun++
		default:
			// Everything else is still a listed job: neutral, action_required, the
			// empty conclusion a job carries while it is running, or a conclusion
			// GitHub adds later. Dropping them would make the counts disagree with
			// the job list above.
			other++
		}
	}
	parts := make([]string, 0, 4)
	if passed > 0 {
		parts = append(parts, fmt.Sprintf("%d passed", passed))
	}
	if failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", failed))
	}
	if notRun > 0 {
		parts = append(parts, fmt.Sprintf("%d not run", notRun))
	}
	if other > 0 {
		parts = append(parts, fmt.Sprintf("%d other", other))
	}
	return strings.Join(parts, ", ")
}

func completenessNote(r *Report) string {
	switch RetrievalStatusValue(r.Retrieval.Status) {
	case RetrievalComplete:
		return ""
	case RetrievalPartial:
		return "  (partial: some logs were unavailable)"
	case RetrievalFailed:
		return "  (failed: no logs could be retrieved)"
	}
	return ""
}

func conclusionColor(conclusion string) string {
	return lifecycle.ConclusionColor(lifecycle.Conclusion(conclusion))
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func truncate(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max == 1 {
		return string(runes[:1])
	}
	return string(runes[:max-1]) + "…"
}
