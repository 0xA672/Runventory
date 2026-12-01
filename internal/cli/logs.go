package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/0xA672/rnv/internal/cache"
	"github.com/0xA672/rnv/internal/discovery"
	"github.com/0xA672/rnv/internal/github"
	"github.com/0xA672/rnv/internal/inspection"
	"github.com/0xA672/rnv/internal/report"
	"github.com/0xA672/rnv/internal/retrieval"
)

// cmdLogs retrieves and prints job logs with optional filtering.
func (a *App) cmdLogs(ctx context.Context, opt Options, client *github.Client, store *cache.Store, resolved discovery.Resolved, jobs []github.Job) int {
	selected, err := discovery.SelectJobs(jobs, discovery.JobFilter{Name: opt.Job, FailedOnly: opt.Failed})
	if err != nil {
		return a.fail(err)
	}
	if len(selected) == 0 {
		a.errorf("rnv: no jobs selected")
		return ExitUnavailable
	}
	res, err := a.retrieve(ctx, opt, client, store, resolved, selected)
	if err != nil {
		return a.fail(err)
	}
	a.printJobLogs(opt, res.Jobs)
	if code := a.checkIncomplete(res); code != ExitOK {
		return code
	}
	return a.checkConclusion(resolved, opt)
}

func (a *App) printJobLogs(opt Options, results []retrieval.JobResult) {
	multiple := len(results) > 1
	for _, res := range results {
		if !res.State.Retrieved() {
			a.errorf("rnv: %s: log %s — %s", res.Job.Name, res.State, res.Reason)
			continue
		}
		data, err := os.ReadFile(res.Path)
		if err != nil {
			a.errorf("rnv: cannot read log for %s: %v", res.Job.Name, err)
			continue
		}
		if multiple {
			fmt.Fprintf(a.Stdout, "===== job: %s (%s) =====\n", res.Job.Name, res.Job.Conclusion)
		}
		if opt.GrepRe != nil {
			a.printMatches(opt, res, data)
		} else {
			a.printRawLog(opt, res, data)
		}
		if multiple {
			fmt.Fprintln(a.Stdout)
		}
	}
}

// printRawLog writes log bytes unmodified unless a line limit is requested.
func (a *App) printRawLog(opt Options, res retrieval.JobResult, data []byte) {
	if opt.Limit > 0 {
		lines := inspection.SplitLines(data)
		if len(lines) > opt.Limit {
			for _, ln := range lines[:opt.Limit] {
				fmt.Fprintln(a.Stdout, ln.Text)
			}
			a.errorf("rnv: truncated %s: showing first %d of %d lines (full log: %s)",
				res.Job.Name, opt.Limit, len(lines), res.Path)
			return
		}
	}
	a.Stdout.Write(data)
	if len(data) > 0 && data[len(data)-1] != '\n' {
		fmt.Fprintln(a.Stdout)
	}
}

func (a *App) printMatches(opt Options, res retrieval.JobResult, data []byte) {
	lines := inspection.SplitLines(data)
	fr := inspection.Filter(lines, inspection.FilterOptions{
		Pattern:    opt.GrepRe,
		Context:    opt.ContextLines,
		MaxMatches: 0,
	})
	if fr.MatchCount == 0 {
		a.errorf("rnv: no matches for %q in %s", opt.Grep, res.Job.Name)
		return
	}
	printed := 0
	truncated := false
	for i, m := range fr.Matches {
		if opt.Limit > 0 && printed >= opt.Limit {
			truncated = true
			break
		}
		if i > 0 {
			fmt.Fprintln(a.Stdout)
		}
		for _, c := range m.Before {
			fmt.Fprintf(a.Stdout, "%s:%d- %s\n", res.Job.Name, c.Number, c.Text)
			printed++
		}
		fmt.Fprintf(a.Stdout, "%s:%d: %s\n", res.Job.Name, m.Line, m.Text)
		printed++
		for _, c := range m.After {
			fmt.Fprintf(a.Stdout, "%s:%d- %s\n", res.Job.Name, c.Number, c.Text)
			printed++
		}
	}
	if truncated {
		a.errorf("rnv: truncated %s: stopped after %d lines (%d matches); full log: %s",
			res.Job.Name, printed, fr.MatchCount, res.Path)
	}
}

// cmdExport writes a report directory (or a single raw log file).
func (a *App) cmdExport(ctx context.Context, opt Options, client *github.Client, store *cache.Store, resolved discovery.Resolved, jobs []github.Job) int {
	selected, err := discovery.SelectJobs(jobs, discovery.JobFilter{Name: opt.Job, FailedOnly: opt.Failed})
	if err != nil {
		return a.fail(err)
	}
	if len(selected) == 0 {
		a.errorf("rnv: no jobs selected for export")
		return ExitUnavailable
	}
	res, err := a.retrieve(ctx, opt, client, store, resolved, selected)
	if err != nil {
		return a.fail(err)
	}
	rep := a.buildReport(resolved, selected, res.Jobs, a.extractFindings(resolved, res.Jobs))

	target := opt.Out
	if target == "" {
		target = "ci-report"
	}
	var singleID int64
	if opt.Job != "" && len(selected) == 1 && strings.HasSuffix(strings.ToLower(target), ".log") {
		singleID = selected[0].ID
	}

	summary, writeErr := report.Write(rep, report.ExportOptions{
		Dir:         target,
		Force:       opt.Force,
		SingleJobID: singleID,
		Read:        a.logReader(store, resolved),
		Protected:   []string{store.Root},
	})
	if writeErr != nil {
		return a.fail(writeErr)
	}

	a.printExportSummary(rep, summary, opt)
	if code := a.checkIncomplete(res); code != ExitOK {
		return code
	}
	return a.checkConclusion(resolved, opt)
}

func (a *App) printExportSummary(rep *report.Report, sum report.ExportSummary, opt Options) {
	switch opt.Format {
	case "json":
		data, err := json.MarshalIndent(sum, "", "  ")
		if err != nil {
			a.errorf("rnv: cannot render JSON: %v", err)
			return
		}
		fmt.Fprintf(a.Stdout, "%s\n", data)
		return
	case "llm":
		a.errorf("rnv: wrote %d files to %s", len(sum.Files), sum.Path)
		rep.WriteLLM(a.Stdout)
	default:
	}
	if sum.Single {
		fmt.Fprintf(a.Stdout, "Exported %s (%s) to %s\n", rep.Jobs[0].Name, humanBytes(sum.Bytes), sum.Path)
		return
	}
	fmt.Fprintf(a.Stdout, "Exported %d job logs to %s\n", sum.Jobs, sum.Path)
	files := append([]string(nil), sum.Files...)
	sort.Strings(files)
	for _, f := range files {
		fmt.Fprintf(a.Stdout, "  %s\n", f)
	}
	if len(sum.Unavailable) > 0 {
		fmt.Fprintf(a.Stdout, "Unavailable logs:\n")
		for _, u := range sum.Unavailable {
			fmt.Fprintf(a.Stdout, "  ! %s\n", u)
		}
	}
	fmt.Fprintf(a.Stdout, "Total: %s\n", humanBytes(sum.Bytes))
}

// logReader returns a streaming reader of raw cached log bytes for export.
func (a *App) logReader(store *cache.Store, resolved discovery.Resolved) func(jobID int64) (io.ReadCloser, error) {
	run := resolved.Selection.Run
	return func(jobID int64) (io.ReadCloser, error) {
		rc, err := store.OpenLog(resolved.Repo, run.ID, run.Attempt, jobID)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("log for job %d is not cached", jobID)
			}
			return nil, err
		}
		return rc, nil
	}
}
