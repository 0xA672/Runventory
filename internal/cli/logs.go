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
	"sync"

	"github.com/0xA672/rnv/internal/cache"
	"github.com/0xA672/rnv/internal/discovery"
	"github.com/0xA672/rnv/internal/fsutil"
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
	if opt.GrepRe == nil {
		a.printRawLogs(opt, results)
		return
	}
	a.printMatchLogs(opt, results)
}

// printRawLogs streams whole logs serially: one job's output is unbounded, so it
// is emitted as it is scanned rather than buffered.
func (a *App) printRawLogs(opt Options, results []retrieval.JobResult) {
	multiple := len(results) > 1
	for _, res := range results {
		if !res.State.Retrieved() {
			a.errorf("rnv: %s: log %s — %s", res.Job.Name, res.State, res.Reason)
			continue
		}
		if multiple {
			fmt.Fprintf(a.Stdout, "===== job: %s (%s) =====\n", res.Job.Name, res.Job.Conclusion)
		}
		a.printRawLog(opt, res)
		if multiple {
			fmt.Fprintln(a.Stdout)
		}
	}
}

// printMatchLogs renders matches per job. A --limit bounds each job's output, so
// jobs can be scanned concurrently and emitted in job order; without a limit one
// job's matches can be as large as its log, so it streams straight through.
func (a *App) printMatchLogs(opt Options, results []retrieval.JobResult) {
	multiple := len(results) > 1
	if multiple && opt.Limit > 0 {
		a.printMatchLogsParallel(opt, results)
		return
	}
	for _, res := range results {
		if !res.State.Retrieved() {
			a.errorf("rnv: %s: log %s — %s", res.Job.Name, res.State, res.Reason)
			continue
		}
		if multiple {
			fmt.Fprintf(a.Stdout, "===== job: %s (%s) =====\n", res.Job.Name, res.Job.Conclusion)
		}
		for _, note := range a.writeMatches(opt, res, a.Stdout) {
			a.errorf("%s", note)
		}
		if multiple {
			fmt.Fprintln(a.Stdout)
		}
	}
}

// printMatchLogsParallel scans jobs concurrently and emits the results in job
// order, so output stays byte-identical to a serial scan while wall-clock time
// drops with the core count. Only used when --limit keeps each buffer bounded.
func (a *App) printMatchLogsParallel(opt Options, results []retrieval.JobResult) {
	type render struct {
		body  string
		notes []string
	}
	out := make([]render, len(results))
	workers := opt.Concurrency
	if workers <= 0 {
		workers = 4
	}
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, res := range results {
		if !res.State.Retrieved() {
			out[i].notes = []string{fmt.Sprintf("rnv: %s: log %s — %s", res.Job.Name, res.State, res.Reason)}
			continue
		}
		wg.Add(1)
		go func(i int, res retrieval.JobResult) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			var b strings.Builder
			out[i].notes = a.writeMatches(opt, res, &b)
			out[i].body = b.String()
		}(i, res)
	}
	wg.Wait()

	for i, res := range results {
		for _, note := range out[i].notes {
			a.errorf("%s", note)
		}
		if !res.State.Retrieved() {
			continue
		}
		fmt.Fprintf(a.Stdout, "===== job: %s (%s) =====\n", res.Job.Name, res.Job.Conclusion)
		fmt.Fprint(a.Stdout, out[i].body)
		fmt.Fprintln(a.Stdout)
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

	// An empty log is a legitimate outcome (a job that produced no output), but
	// printing nothing at all is indistinguishable from a silent failure.
	if info, statErr := f.Stat(); statErr == nil && info.Size() == 0 {
		a.errorf("rnv: %s: log is empty", res.Job.Name)
		return
	}

	if opt.Limit > 0 {
		a.printFirstLines(f, res, opt.Limit)
		return
	}

	tail := &fsutil.LastByteWriter{W: a.Stdout}
	buf := fsutil.GetBuffer()
	defer fsutil.PutBuffer(buf)
	if _, err := io.CopyBuffer(tail, f, buf); err != nil {
		a.errorf("rnv: cannot read log for %s: %v", res.Job.Name, err)
		return
	}
	if tail.N > 0 && tail.Last != '\n' {
		fmt.Fprintln(a.Stdout)
	}
}

// stdoutNewline is written once per emitted log line, so it is shared rather
// than allocated per line: a --limit 100000 run over a large log would otherwise
// create a heap object per line.
var stdoutNewline = []byte{'\n'}

// printFirstLines streams at most limit lines and reports on stderr whether more
// remain. It reads the log once: the line after the last emitted one is the only
// look-ahead needed, so the scan never runs past cap+1 lines and no rewind is
// required. Because the scan never stops early, an at-the-cap log is
// indistinguishable from a longer one without that extra line — reading it is
// the decision.
func (a *App) printFirstLines(f *os.File, res retrieval.JobResult, limit int) {
	var (
		emitted   int
		longLines int
		more      bool
		writeErr  bool
	)
	err := inspection.EachLine(f, inspection.DefaultMaxLineBytes, func(line []byte, truncated bool) bool {
		if emitted >= limit {
			more = true
			return false
		}
		if truncated {
			longLines++
		}
		if _, err := a.Stdout.Write(line); err != nil {
			writeErr = true
			return false
		}
		if _, err := a.Stdout.Write(stdoutNewline); err != nil {
			writeErr = true
			return false
		}
		emitted++
		return true
	})
	if err != nil {
		a.errorf("rnv: cannot read log for %s: %v", res.Job.Name, err)
		return
	}
	if writeErr {
		a.errorf("rnv: cannot write log for %s", res.Job.Name)
		return
	}
	a.reportLongLines(res, longLines)
	if more {
		// No total is reported: counting it would require scanning the rest of
		// the file, which is the cost --limit exists to avoid.
		a.errorf("rnv: truncated %s: showing first %d lines (more remain); full log: %s",
			res.Job.Name, limit, res.Path)
	}
}

// writeMatches renders one job's matching lines to w and returns the stderr
// notes to report, in the order they were discovered. Rendering to an arbitrary
// writer is what lets the parallel path buffer a job and emit it in order while
// the serial path streams straight to stdout.
func (a *App) writeMatches(opt Options, res retrieval.JobResult, w io.Writer) []string {
	var notes []string
	f, err := os.Open(res.Path)
	if err != nil {
		return []string{fmt.Sprintf("rnv: cannot read log for %s: %v", res.Job.Name, err)}
	}
	defer f.Close()

	fr, err := inspection.StreamFilter(f, inspection.FilterOptions{
		Pattern: opt.GrepRe,
		Literal: opt.GrepLiteral,
		Context: opt.ContextLines,
		// No match past the line limit can be printed: each costs at least one
		// rendered line, and context only pushes output further past it.
		MaxMatches: opt.Limit,
	}, inspection.DefaultMaxLineBytes)
	if err != nil {
		return []string{fmt.Sprintf("rnv: cannot read log for %s: %v", res.Job.Name, err)}
	}
	if fr.TruncatedLines > 0 {
		notes = append(notes, fmt.Sprintf(
			"rnv: %s: %d line(s) longer than %d bytes were matched on a prefix only",
			res.Job.Name, fr.TruncatedLines, inspection.DefaultMaxLineBytes))
	}
	if fr.MatchCount == 0 {
		notes = append(notes, fmt.Sprintf("rnv: no matches for %q in %s", opt.Grep, res.Job.Name))
		return notes
	}
	printed := 0
	truncated := false
	for i, m := range fr.Matches {
		if opt.Limit > 0 && printed >= opt.Limit {
			truncated = true
			break
		}
		if i > 0 {
			fmt.Fprintln(w)
		}
		before, after := len(m.Before), len(m.After)
		if opt.Limit > 0 {
			remaining := opt.Limit - printed
			if before+1+after > remaining {
				// A whole block no longer fits. Drop the trailing after-context
				// first, then the earliest before-context lines, but always keep
				// the match line so a truncated block never hides what matched.
				before = min(before, remaining-1)
				after = min(after, remaining-1-before)
				truncated = true
			}
		}
		for _, c := range m.Before[len(m.Before)-before:] {
			fmt.Fprintf(w, "%s:%d- %s\n", res.Job.Name, c.Number, c.Text)
			printed++
		}
		fmt.Fprintf(w, "%s:%d: %s\n", res.Job.Name, m.Line, m.Text)
		printed++
		for _, c := range m.After[:after] {
			fmt.Fprintf(w, "%s:%d- %s\n", res.Job.Name, c.Number, c.Text)
			printed++
		}
	}
	// CapApplied means matches were dropped from the result set above; the loop
	// otherwise only notices truncation when one more match was available.
	if truncated || fr.CapApplied {
		notes = append(notes, fmt.Sprintf(
			"rnv: truncated %s: stopped after %d lines (%d matches); full log: %s",
			res.Job.Name, printed, fr.MatchCount, res.Path))
	}
	return notes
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
	res, findings, err := a.retrieveWithFindings(ctx, opt, client, store, resolved, selected)
	if err != nil {
		return a.fail(err)
	}
	rep := a.buildReport(resolved, selected, res.Jobs, findings)

	target := opt.Out
	if target == "" {
		target = "ci-report"
	}
	var singleID int64
	if strings.HasSuffix(strings.ToLower(target), ".log") {
		// A .log target names one file, so it can only carry one job's log.
		// Silently creating a directory called "out.log" hides that mismatch.
		if len(selected) != 1 {
			a.errorf("rnv: -o %s requires exactly one job; %d selected (drop the .log suffix or narrow --job)",
				target, len(selected))
			return ExitUsage
		}
		singleID = selected[0].ID
	}

	summary, writeErr := report.Write(rep, report.ExportOptions{
		Dir:         target,
		Force:       opt.Force,
		Concurrency: opt.Concurrency,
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

// printExportSummary reports what an export wrote. The contract is fixed per
// format so a caller always knows which stream carries the report:
//
//	text: human summary on stdout
//	json: the summary document on stdout
//	llm:  the full report on stdout, with the one-line file summary on stderr
//
// `logs` has no such summary: it streams log content on stdout.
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
		// The report is the whole stdout payload for this format: returning here
		// keeps the human summary below off the report's stream.
		a.errorf("rnv: wrote %d files to %s", len(sum.Files), sum.Path)
		rep.WriteLLM(a.Stdout)
		return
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
