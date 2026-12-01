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
		if multiple {
			fmt.Fprintf(a.Stdout, "===== job: %s (%s) =====\n", res.Job.Name, res.Job.Conclusion)
		}
		if opt.GrepRe != nil {
			a.printMatches(opt, res)
		} else {
			a.printRawLog(opt, res)
		}
		if multiple {
			fmt.Fprintln(a.Stdout)
		}
	}
}

// openLog opens a retrieved job log for streaming inspection.
func (a *App) openLog(res retrieval.JobResult) (*os.File, bool) {
	f, err := os.Open(res.Path)
	if err != nil {
		a.errorf("rnv: cannot read log for %s: %v", res.Job.Name, err)
		return nil, false
	}
	return f, true
}

// reportLongLines warns once when matching had to truncate over-long lines.
func (a *App) reportLongLines(res retrieval.JobResult, n int) {
	if n > 0 {
		a.errorf("rnv: %s: %d line(s) longer than %d bytes were matched on a prefix only",
			res.Job.Name, n, inspection.DefaultMaxLineBytes)
	}
}

// printRawLog streams log bytes unmodified unless a line limit is requested.
func (a *App) printRawLog(opt Options, res retrieval.JobResult) {
	f, ok := a.openLog(res)
	if !ok {
		return
	}
	defer f.Close()

	if opt.Limit > 0 {
		// Counting the lines means scanning the file; keeping only the first
		// opt.Limit matches keeps the scan itself bounded.
		fr, err := inspection.StreamFilter(f, inspection.FilterOptions{MaxMatches: opt.Limit},
			inspection.DefaultMaxLineBytes)
		if err != nil {
			a.errorf("rnv: cannot read log for %s: %v", res.Job.Name, err)
			return
		}
		a.reportLongLines(res, fr.TruncatedLines)
		// The cap only allows a "fits entirely" decision while the file is
		// proven to hold nothing past what was scanned. That is certain once
		// the scan consumed the whole file; otherwise a line-counting scan
		// cannot distinguish "exactly at the cap" from "more lines follow".
		if fr.MatchCount > opt.Limit || (fr.MatchCount == opt.Limit && !a.consumeRest(f, res.Job.Name)) {
			for _, m := range fr.Matches {
				fmt.Fprintln(a.Stdout, m.Text)
			}
			a.errorf("rnv: truncated %s: showing first %d of %d lines (full log: %s)",
				res.Job.Name, opt.Limit, fr.MatchCount, res.Path)
			return
		}
		// Under the limit: rewind and emit the log unchanged.
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			a.errorf("rnv: cannot read log for %s: %v", res.Job.Name, err)
			return
		}
	}

	tail := &lastByteWriter{w: a.Stdout}
	if _, err := io.Copy(tail, f); err != nil {
		a.errorf("rnv: cannot read log for %s: %v", res.Job.Name, err)
		return
	}
	if tail.n > 0 && tail.last != '\n' {
		fmt.Fprintln(a.Stdout)
	}
}

// lastByteWriter records the final byte written so a log can be terminated with
// a newline without holding it in memory.
type lastByteWriter struct {
	w    io.Writer
	n    int64
	last byte
}

func (l *lastByteWriter) Write(p []byte) (int, error) {
	n, err := l.w.Write(p)
	if n > 0 {
		l.last = p[n-1]
		l.n += int64(n)
	}
	return n, err
}

// consumeRest drains f to EOF and reports whether it was already at EOF. A
// caller that stopped scanning a log at a cap uses it to tell "there was
// nothing beyond the cap" from "the cap hid more lines" without re-reading what
// the scan already consumed.
func (a *App) consumeRest(f *os.File, jobName string) bool {
	buf := make([]byte, 32*1024)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			// At least one byte past the cap: there is more log to show.
			return false
		}
		if err == io.EOF {
			return true
		}
		if err != nil {
			a.errorf("rnv: cannot read log for %s: %v", jobName, err)
			return false
		}
	}
}

func (a *App) printMatches(opt Options, res retrieval.JobResult) {
	f, ok := a.openLog(res)
	if !ok {
		return
	}
	defer f.Close()

	fr, err := inspection.StreamFilter(f, inspection.FilterOptions{
		Pattern: opt.GrepRe,
		Context: opt.ContextLines,
		// No match past the line limit can be printed: each costs at least one
		// rendered line, and context only pushes output further past it.
		MaxMatches: opt.Limit,
	}, inspection.DefaultMaxLineBytes)
	if err != nil {
		a.errorf("rnv: cannot read log for %s: %v", res.Job.Name, err)
		return
	}
	a.reportLongLines(res, fr.TruncatedLines)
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
	// CapApplied means matches were dropped from the result set above; the loop
	// otherwise only notices truncation when one more match was available.
	if truncated || fr.CapApplied {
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
