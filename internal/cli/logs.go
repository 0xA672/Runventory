package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/0xA672/rnv/internal/cache"
	"github.com/0xA672/rnv/internal/discovery"
	"github.com/0xA672/rnv/internal/fsutil"
	"github.com/0xA672/rnv/internal/github"
	"github.com/0xA672/rnv/internal/inspection"
	"github.com/0xA672/rnv/internal/parallel"
	"github.com/0xA672/rnv/internal/report"
	"github.com/0xA672/rnv/internal/retrieval"
)

// cmdLogs retrieves and prints job logs with optional filtering.
func (a *App) cmdLogs(ctx context.Context, opt Options, client *github.Client, store *cache.Store, resolved discovery.Resolved, jobs []github.Job) (code int) {
	selected, err := discovery.SelectJobs(jobs, discovery.JobFilter{Name: opt.Job, FailedOnly: opt.Failed})
	if err != nil {
		return a.fail(err)
	}
	if len(selected) == 0 {
		a.errorf("rnv: no jobs selected")
		return ExitUnavailable
	}
	// Buffer this command's stdout: the serial paths write a line at a time, so a
	// capped run over a large log would otherwise cost a syscall per line. Notes
	// go to stderr, a separate stream, so buffering cannot reorder them.
	bw := bufio.NewWriterSize(a.Stdout, 64<<10)
	out := a.Stdout
	a.Stdout = bw
	defer func() {
		a.Stdout = out
		if flushErr := bw.Flush(); flushErr != nil {
			a.errorf("rnv: cannot write log: %v", flushErr)
			code = ExitFailure
		}
	}()

	res, err := a.retrieve(ctx, opt, client, store, resolved, selected)
	if err != nil {
		return a.fail(err)
	}
	if err := a.printJobLogs(ctx, opt, res.Jobs); err != nil {
		return a.fail(err)
	}
	if c := a.checkIncomplete(res); c != ExitOK {
		return c
	}
	return a.checkConclusion(resolved, opt)
}

// isCtxErr reports whether err is a context cancellation or deadline. Every
// scan path propagates it instead of reporting it as a read or write failure,
// so Ctrl-C during a huge scan stops promptly and is reported as what it is.
func isCtxErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// ctxReader makes a plain copy cancellable: a raw dump of a huge log must stop
// on Ctrl-C too, not only the line scans.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// printJobLogs prints every retrieved log. It returns a non-nil error only for
// cancellation, which aborts the command; every other failure is reported as a
// note and the remaining jobs are still printed.
func (a *App) printJobLogs(ctx context.Context, opt Options, results []retrieval.JobResult) error {
	if opt.GrepRe == nil {
		return a.printRawLogs(ctx, opt, results)
	}
	return a.printMatchLogs(ctx, opt, results)
}

// printRawLogs streams whole logs serially: one job's output is unbounded, so it
// is emitted as it is scanned rather than buffered.
func (a *App) printRawLogs(ctx context.Context, opt Options, results []retrieval.JobResult) error {
	multiple := len(results) > 1
	for _, res := range results {
		if !res.State.Retrieved() {
			a.errorf("rnv: %s: log %s — %s", report.OneLine(res.Job.Name), res.State, res.Reason)
			continue
		}
		if multiple {
			fmt.Fprintf(a.Stdout, "===== job: %s (%s) =====\n", report.OneLine(res.Job.Name), res.Job.Conclusion)
		}
		if err := a.printRawLog(ctx, opt, res); err != nil {
			return err
		}
		if multiple {
			fmt.Fprintln(a.Stdout)
		}
	}
	return nil
}

// matchOptions derives the grep matchers once per command. Every job's scan
// reuses this value, so the prefilter and the literal automaton (up to a few
// megabytes for a wide alternation) are not rebuilt per job.
func matchOptions(opt Options) inspection.FilterOptions {
	return inspection.FilterOptions{
		Pattern: opt.GrepRe,
		Literal: opt.GrepLiteral,
		Context: opt.ContextLines,
		// No match past the line limit can be printed: each costs at least one
		// rendered line, and context only pushes output further past it.
		MaxMatches: opt.Limit,
	}.Prepared()
}

// printMatchLogs renders matches per job. A --limit bounds each job's output, so
// jobs can be scanned concurrently and buffered until their turn. Without a
// limit one job's output can be as large as its log, so jobs are still scanned
// concurrently but each renders into a bounded pipe that the main goroutine
// drains in job order: wall-clock drops with the core count while memory stays
// bounded by the pipe size.
func (a *App) printMatchLogs(ctx context.Context, opt Options, results []retrieval.JobResult) error {
	multiple := len(results) > 1
	fopt := matchOptions(opt)
	if multiple {
		if opt.Limit > 0 {
			return a.printMatchLogsParallel(ctx, fopt, opt, results)
		}
		return a.printMatchLogsStreaming(ctx, fopt, opt, results)
	}
	for _, res := range results {
		if !res.State.Retrieved() {
			a.errorf("rnv: %s: log %s — %s", report.OneLine(res.Job.Name), res.State, res.Reason)
			continue
		}
		notes, writeErr := a.writeMatchesForJob(ctx, fopt, opt, res, a.Stdout)
		for _, note := range notes {
			a.errorf("%s", note)
		}
		if isCtxErr(writeErr) {
			return writeErr
		}
		if writeErr != nil {
			a.errorf("rnv: cannot write log for %s", report.OneLine(res.Job.Name))
		}
	}
	return nil
}

// logWorkers bounds the number of concurrent log scanners with the same clamp
// retrieval uses, so --concurrency cannot mean one thing for downloads and
// another for the scans that follow them.
func logWorkers(n int) int { return parallel.Workers(n) }

// printMatchLogsParallel scans jobs concurrently, buffers each job's bounded
// output, and emits the results in job order, so output stays byte-identical to
// a serial scan while wall-clock time drops with the core count. Only used when
// --limit keeps each buffer bounded.
func (a *App) printMatchLogsParallel(ctx context.Context, fopt inspection.FilterOptions, opt Options, results []retrieval.JobResult) error {
	type render struct {
		body  string
		notes []string
	}
	out := make([]render, len(results))
	workers := logWorkers(opt.Concurrency)
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, res := range results {
		if !res.State.Retrieved() {
			continue
		}
		wg.Add(1)
		go func(i int, res retrieval.JobResult) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			var b strings.Builder
			// A strings.Builder cannot fail, so the write error is irrelevant here.
			out[i].notes, _ = a.writeMatchesTo(ctx, fopt, opt, res, &b)
			out[i].body = b.String()
		}(i, res)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		// A cancelled scan leaves partial bodies behind; printing them with
		// their "no matches" style notes would misreport what was searched.
		return err
	}

	for i, res := range results {
		if !res.State.Retrieved() {
			a.errorf("rnv: %s: log %s — %s", report.OneLine(res.Job.Name), res.State, res.Reason)
			continue
		}
		fmt.Fprintf(a.Stdout, "===== job: %s (%s) =====\n", report.OneLine(res.Job.Name), res.Job.Conclusion)
		fmt.Fprint(a.Stdout, out[i].body)
		fmt.Fprintln(a.Stdout)
		// Notes follow the body, matching the serial path, so a merged 2>&1
		// transcript does not depend on which path ran.
		for _, note := range out[i].notes {
			a.errorf("%s", note)
		}
	}
	return nil
}

// printMatchLogsStreaming scans jobs concurrently and drains their output in job
// order. Each worker renders into its own pipe, so a job that is not yet due
// blocks on a full pipe instead of buffering its whole output; memory is
// bounded by workers x pipe size rather than by log size.
func (a *App) printMatchLogsStreaming(ctx context.Context, fopt inspection.FilterOptions, opt Options, results []retrieval.JobResult) error {
	type stream struct {
		pr    *io.PipeReader
		pw    *io.PipeWriter
		done  chan struct{}
		notes []string
	}
	streams := make([]stream, len(results))
	workers := logWorkers(opt.Concurrency)
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	// Workers take their slot in job order: each one first waits for its
	// predecessor to be running. Without that chain a later job could grab every
	// slot and block on its full pipe while the drain waits for an earlier job
	// whose worker never started — a deadlock that depends on scheduling.
	prev := make(chan struct{})
	close(prev)

	for i, res := range results {
		if !res.State.Retrieved() {
			continue
		}
		pr, pw := io.Pipe()
		streams[i] = stream{pr: pr, pw: pw, done: make(chan struct{})}
		gate := make(chan struct{})
		wg.Add(1)
		go func(i int, res retrieval.JobResult, prev, gate chan struct{}) {
			defer wg.Done()
			<-prev
			sem <- struct{}{}
			close(gate)
			defer func() { <-sem }()
			s := &streams[i]
			bw := bufio.NewWriterSize(s.pw, 64<<10)
			notes, writeErr := a.writeMatchesTo(ctx, fopt, opt, res, bw)
			if writeErr == nil {
				writeErr = bw.Flush()
			}
			s.notes = notes
			s.pw.CloseWithError(writeErr)
			close(s.done)
		}(i, res, prev, gate)
		prev = gate
	}

	aborted := false
	for i, res := range results {
		if !res.State.Retrieved() {
			a.errorf("rnv: %s: log %s — %s", report.OneLine(res.Job.Name), res.State, res.Reason)
			continue
		}
		s := &streams[i]
		if !aborted {
			fmt.Fprintf(a.Stdout, "===== job: %s (%s) =====\n", report.OneLine(res.Job.Name), res.Job.Conclusion)
			if _, copyErr := io.Copy(a.Stdout, s.pr); copyErr != nil {
				aborted = true
				if !isCtxErr(copyErr) {
					a.errorf("rnv: cannot write log for %s", report.OneLine(res.Job.Name))
				}
				// Nothing will drain the remaining pipes now, so close their read
				// ends: a worker's next write fails instead of blocking forever.
				for j := i; j < len(results); j++ {
					if streams[j].pr != nil {
						streams[j].pr.CloseWithError(copyErr)
					}
				}
			} else {
				fmt.Fprintln(a.Stdout)
			}
		}
		<-s.done
		if !aborted {
			for _, note := range s.notes {
				a.errorf("%s", note)
			}
		}
	}
	wg.Wait()
	return ctx.Err()
}

// openLog opens a retrieved job log for streaming inspection.
func (a *App) openLog(res retrieval.JobResult) (*os.File, bool) {
	f, err := os.Open(res.Path)
	if err != nil {
		a.errorf("rnv: cannot read log for %s: %v", report.OneLine(res.Job.Name), err)
		return nil, false
	}
	return f, true
}

// reportLongLines warns once when matching had to truncate over-long lines.
func (a *App) reportLongLines(res retrieval.JobResult, n int) {
	if n > 0 {
		a.errorf("rnv: %s: %d line(s) longer than %d bytes were evaluated on a prefix only; matches past the prefix are not found",
			report.OneLine(res.Job.Name), n, inspection.DefaultMaxLineBytes)
	}
}

// printRawLog streams log bytes unmodified unless a line limit is requested.
func (a *App) printRawLog(ctx context.Context, opt Options, res retrieval.JobResult) error {
	f, ok := a.openLog(res)
	if !ok {
		return nil
	}
	defer f.Close()

	// An empty log is a legitimate outcome (a job that produced no output), but
	// printing nothing at all is indistinguishable from a silent failure.
	if info, statErr := f.Stat(); statErr == nil && info.Size() == 0 {
		a.errorf("rnv: %s: log is empty", report.OneLine(res.Job.Name))
		return nil
	}

	if opt.Limit > 0 {
		return a.printFirstLines(ctx, f, res, opt.Limit)
	}

	tail := &fsutil.LastByteWriter{W: a.Stdout}
	buf := fsutil.GetBuffer()
	defer fsutil.PutBuffer(buf)
	if _, err := io.CopyBuffer(tail, ctxReader{ctx: ctx, r: f}, buf); err != nil {
		if isCtxErr(err) {
			return err
		}
		a.errorf("rnv: cannot read log for %s: %v", report.OneLine(res.Job.Name), err)
		return nil
	}
	if tail.N > 0 && tail.Last != '\n' {
		fmt.Fprintln(a.Stdout)
	}
	return nil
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
func (a *App) printFirstLines(ctx context.Context, f *os.File, res retrieval.JobResult, limit int) error {
	var (
		emitted   int
		longLines int
		more      bool
		writeErr  bool
	)
	// One buffered writer: a line and its newline go out together, and a large
	// --limit costs a handful of writes instead of two per line.
	bw := bufio.NewWriterSize(a.Stdout, 64<<10)
	err := inspection.EachLine(ctx, f, inspection.DefaultMaxLineBytes, func(line []byte, truncated bool) bool {
		if emitted >= limit {
			more = true
			return false
		}
		if truncated {
			longLines++
		}
		if _, err := bw.Write(line); err != nil {
			writeErr = true
			return false
		}
		if err := bw.WriteByte('\n'); err != nil {
			writeErr = true
			return false
		}
		emitted++
		return true
	})
	if flushErr := bw.Flush(); flushErr != nil {
		writeErr = true
	}
	if err != nil {
		if isCtxErr(err) {
			return err
		}
		a.errorf("rnv: cannot read log for %s: %v", report.OneLine(res.Job.Name), err)
		return nil
	}
	if writeErr {
		a.errorf("rnv: cannot write log for %s", report.OneLine(res.Job.Name))
		return nil
	}
	a.reportLongLines(res, longLines)
	if more {
		// No total is reported: counting it would require scanning the rest of
		// the file, which is the cost --limit exists to avoid.
		a.errorf("rnv: truncated %s: showing first %d lines (more remain); full log: %s",
			report.OneLine(res.Job.Name), limit, res.Path)
	}
	return nil
}

// errStopRendering stops a scan once the line cap makes further matches
// unprintable. It is not a failure: the truncation note reports it.
var errStopRendering = errors.New("render limit reached")

// errWriteFailed marks a failure writing rendered output, which the caller must
// report as a failed write rather than a failed read.
var errWriteFailed = errors.New("write failed")

// writeMatchesTo renders one job's matching lines to w and returns the stderr
// notes to report, in the order they were discovered. Rendering to an arbitrary
// writer is what lets the parallel paths buffer or pipe a job while the serial
// path streams straight to stdout.
//
// Matches are rendered as the scanner closes their context window, so memory is
// bounded by the context window instead of growing with the match count: an
// unlimited grep over a huge log no longer holds its whole match list.
// A non-nil error is a write failure or a cancellation; read failures are
// returned as notes.
func (a *App) writeMatchesTo(ctx context.Context, fopt inspection.FilterOptions, opt Options, res retrieval.JobResult, w io.Writer) ([]string, error) {
	f, err := os.Open(res.Path)
	if err != nil {
		return []string{fmt.Sprintf("rnv: cannot read log for %s: %v", report.OneLine(res.Job.Name), err)}, nil
	}
	defer f.Close()

	job := report.OneLine(res.Job.Name)
	printed := 0
	truncated := false
	first := true
	stats, err := inspection.StreamFilterFn(ctx, f, fopt, inspection.DefaultMaxLineBytes, func(m inspection.Match) error {
		if opt.Limit > 0 && printed >= opt.Limit {
			truncated = true
			return errStopRendering
		}
		if !first {
			if _, writeErr := fmt.Fprintln(w); writeErr != nil {
				return fmt.Errorf("%w: %v", errWriteFailed, writeErr)
			}
		}
		first = false
		n, cut, writeErr := renderMatch(w, job, m, opt.Limit, printed)
		printed = n
		if cut {
			truncated = true
		}
		if writeErr != nil {
			return fmt.Errorf("%w: %v", errWriteFailed, writeErr)
		}
		return nil
	})
	var writeErr error
	switch {
	case err == nil, errors.Is(err, errStopRendering):
	case errors.Is(err, errWriteFailed):
		writeErr = err
	case isCtxErr(err):
		// Cancellation is neither a note nor a write failure: the caller must
		// abandon the command.
		return nil, err
	default:
		return []string{fmt.Sprintf("rnv: cannot read log for %s: %v", job, err)}, nil
	}
	return matchNotes(opt, res, job, stats, printed, truncated), writeErr
}

// matchNotes builds the stderr notes for one job's matches. Both the serial and
// the chunked path report through it, so the two cannot drift apart in wording
// or in what they are willing to claim.
func matchNotes(opt Options, res retrieval.JobResult, job string, stats inspection.FilterStats, printed int, truncated bool) []string {
	var notes []string
	if stats.TruncatedLines > 0 {
		notes = append(notes, fmt.Sprintf(
			"rnv: %s: %d line(s) longer than %d bytes were evaluated on a prefix only; matches past the prefix are not found",
			job, stats.TruncatedLines, inspection.DefaultMaxLineBytes))
	}
	if stats.MatchCount == 0 {
		notes = append(notes, fmt.Sprintf("rnv: no matches for %q in %s", opt.Grep, job))
		return notes
	}
	// CapApplied means matches were dropped from the result set above; the
	// render loop otherwise only notices truncation when one more match fits.
	//
	// The scan stops at the cap, so how many matches the log actually holds is
	// unknown: printing stats.MatchCount here would present the matches seen up
	// to the stop as a total, which is exactly the claim this file refuses to
	// make elsewhere.
	if truncated || stats.CapApplied {
		notes = append(notes, fmt.Sprintf(
			"rnv: truncated %s: stopped after %d lines; more may remain; full log: %s",
			job, printed, res.Path))
	}
	return notes
}

// chunkedGrepMinBytes is the file size from which one log's scan is split across
// workers. Below it the fan-out and the ordered merge cost more than the scan.
var chunkedGrepMinBytes int64 = 8 << 20

// writeMatchesForJob renders one job's matches, splitting a large context-free
// scan across workers.
//
// A chunked scan is only equivalent to a serial one when every match is decided
// by its own line. Context needs the neighbouring lines, so a boundary would
// have to stitch them; and --limit stops the serial scan at the cap anyway, so
// there is nothing left to parallelise.
func (a *App) writeMatchesForJob(ctx context.Context, fopt inspection.FilterOptions, opt Options, res retrieval.JobResult, w io.Writer) ([]string, error) {
	workers := logWorkers(opt.Concurrency)
	if opt.ContextLines == 0 && opt.Limit == 0 && workers > 1 {
		if info, err := os.Stat(res.Path); err == nil && info.Size() >= chunkedGrepMinBytes {
			return a.writeMatchesChunked(ctx, fopt, opt, res, w, info.Size(), workers)
		}
	}
	return a.writeMatchesTo(ctx, fopt, opt, res, w)
}

// writeMatchesChunked scans one log in parallel sections and emits them in order.
// Each worker renders into its own bounded pipe, so a match-dense section blocks
// its writer instead of buffering the whole log, while a sparse one — the case
// this exists for — runs to completion and waits to be drained.
func (a *App) writeMatchesChunked(ctx context.Context, fopt inspection.FilterOptions, opt Options, res retrieval.JobResult, w io.Writer, size int64, workers int) ([]string, error) {
	// A chunked scan cannot stitch context across a boundary: scanChunk only
	// renumbers the match line, so before/after context would carry
	// section-local numbers. writeMatchesForJob already guards on
	// ContextLines == 0; normalize here too so the invariant holds locally
	// and a future caller cannot silently get wrong context line numbers.
	fopt.Context = 0
	job := report.OneLine(res.Job.Name)
	f, err := os.Open(res.Path)
	if err != nil {
		return []string{fmt.Sprintf("rnv: cannot read log for %s: %v", job, err)}, nil
	}
	// The log's sparse line index, when the cache recorded one, makes the
	// split a few small reads instead of a full sequential pass over the file.
	chunks, splitErr := inspection.SplitChunksIndexed(ctx, f, size, workers, res.LineIndex)
	f.Close()
	if isCtxErr(splitErr) {
		return nil, splitErr
	}
	if splitErr != nil || len(chunks) < 2 {
		// A file that cannot be split is scanned serially; losing the whole log
		// to a failed split would be a worse answer than a slower scan.
		return a.writeMatchesTo(ctx, fopt, opt, res, w)
	}

	type section struct {
		pr    *io.PipeReader
		pw    *io.PipeWriter
		done  chan struct{}
		stats inspection.FilterStats
		err   error
	}
	sections := make([]section, len(chunks))
	stop := make(chan struct{})
	var stopOnce sync.Once
	var wg sync.WaitGroup
	for i := range chunks {
		pr, pw := io.Pipe()
		sections[i] = section{pr: pr, pw: pw, done: make(chan struct{})}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := &sections[i]
			s.stats, s.err = scanChunk(ctx, res.Path, chunks[i], fopt, job, s.pw, stop)
			if errors.Is(s.err, errStopRendering) {
				s.err = nil
			}
			s.pw.CloseWithError(s.err)
			close(s.done)
		}(i)
	}

	var (
		total    inspection.FilterStats
		printed  int
		firstOut = true
		head     = make([]byte, 1)
		writeErr error
	)
	halt := func(err error) {
		if writeErr == nil {
			writeErr = err
		}
		stopOnce.Do(func() { close(stop) })
		for j := range sections {
			sections[j].pr.CloseWithError(err)
		}
	}
	for i := range sections {
		s := &sections[i]
		// A pipe read error here is the section worker's own failure (it closed
		// the pipe with s.err): a read failure, handled below via s.err, not a
		// write failure, so it must not halt.
		n, _ := io.ReadFull(s.pr, head)
		if n == 1 && writeErr == nil {
			// A section that produced nothing must not introduce a separator, and
			// the first block of the log must not be led by one.
			if !firstOut {
				if _, err := w.Write(stdoutNewline); err != nil {
					halt(err)
				}
			}
			if writeErr == nil {
				firstOut = false
				if _, err := w.Write(head[:1]); err != nil {
					halt(err)
				} else if _, err := io.Copy(w, s.pr); err != nil {
					// Copy fails on a write to w or on the worker's read error.
					// halt closes the pipes either way (a worker blocked on a
					// full pipe must be released); the s.err check below tells
					// the two apart once the worker has finished.
					halt(err)
				}
			}
		}
		<-s.done
		total.TotalLines += s.stats.TotalLines
		total.TruncatedLines += s.stats.TruncatedLines
		total.MatchCount += s.stats.MatchCount
		printed += s.stats.MatchCount
		if isCtxErr(s.err) {
			// Cancelled mid-scan: not a read failure, and not something the
			// notes should describe as a completed search.
			writeErr = nil
			stopOnce.Do(func() { close(stop) })
			for j := range sections {
				sections[j].pr.CloseWithError(s.err)
			}
			wg.Wait()
			return nil, s.err
		}
		// A worker failure is a read failure, reported as a note like the
		// serial path. halt may have fired on the pipe error it caused; that
		// does not make it a write failure.
		if s.err != nil && (writeErr == nil || errors.Is(writeErr, s.err)) {
			writeErr = nil
			stopOnce.Do(func() { close(stop) })
			for j := range sections {
				sections[j].pr.CloseWithError(s.err)
			}
			wg.Wait()
			return []string{fmt.Sprintf("rnv: cannot read log for %s: %v", job, s.err)}, nil
		}
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if writeErr != nil {
		return matchNotes(opt, res, job, total, printed, false), fmt.Errorf("%w: %v", errWriteFailed, writeErr)
	}
	return matchNotes(opt, res, job, total, printed, false), nil
}

// openChunkFile opens a log for a chunk scan. It is a variable so tests can
// force a chunk-open failure and verify it is classified as a read failure.
var openChunkFile = os.Open

// scanChunk renders the matches of one section into w. Blocks are separated
// inside the section but never led by a separator: the drainer inserts one
// between non-empty sections, which is what keeps the merged stream identical to
// a serial scan down to the byte.
func scanChunk(ctx context.Context, path string, chunk inspection.Chunk, fopt inspection.FilterOptions, job string, w io.Writer, stop <-chan struct{}) (inspection.FilterStats, error) {
	var stats inspection.FilterStats
	f, err := openChunkFile(path)
	if err != nil {
		return stats, err
	}
	defer f.Close()

	bw := bufio.NewWriterSize(w, 64<<10)
	first := true
	stats, err = inspection.StreamFilterFn(ctx, io.NewSectionReader(f, chunk.Offset, chunk.Length), fopt,
		inspection.DefaultMaxLineBytes, func(m inspection.Match) error {
			select {
			case <-stop:
				return errStopRendering
			default:
			}
			// Line numbers are local to the section; the chunk knows the global
			// number of its first line.
			m.Line += chunk.FirstLine - 1
			if !first {
				if _, err := bw.WriteString("\n"); err != nil {
					return err
				}
			}
			first = false
			_, _, writeErr := renderMatch(bw, job, m, 0, 0)
			return writeErr
		})
	if flushErr := bw.Flush(); err == nil {
		err = flushErr
	}
	return stats, err
}

// renderBufPool holds the scratch buffers renderMatch formats into. Formatting
// with append+strconv and one Write per line keeps a dense-match grep from
// paying fmt's per-call allocations.
var renderBufPool = sync.Pool{New: func() any { b := make([]byte, 0, 512); return &b }}

// renderMatch writes one match and its context, trimming the block to fit the
// remaining line budget. It returns the new printed count, whether the block was
// trimmed, and any write error.
func renderMatch(w io.Writer, job string, m inspection.Match, limit, printed int) (int, bool, error) {
	// The caller never enters with the budget exhausted (the emit callback stops
	// at opt.Limit first), but the clamping below computes remaining-1 and would
	// slice with a negative bound if it did. Stating the invariant here keeps a
	// refactor of that check from reintroducing a panic two frames away.
	if limit > 0 && printed >= limit {
		return printed, true, nil
	}
	before, after := len(m.Before), len(m.After)
	truncated := false
	if limit > 0 {
		remaining := limit - printed
		if before+1+after > remaining {
			// A whole block no longer fits. Drop the trailing after-context
			// first, then the earliest before-context lines, but always keep the
			// match line so a truncated block never hides what matched.
			before = min(before, remaining-1)
			after = min(after, remaining-1-before)
			truncated = true
		}
	}
	bp := renderBufPool.Get().(*[]byte)
	defer renderBufPool.Put(bp)
	buf := (*bp)[:0]
	// write emits "job:number<sep>text\n" in one Write.
	write := func(number int, sep, text string) error {
		buf = append(buf[:0], job...)
		buf = append(buf, ':')
		buf = strconv.AppendInt(buf, int64(number), 10)
		buf = append(buf, sep...)
		buf = append(buf, text...)
		buf = append(buf, '\n')
		_, err := w.Write(buf)
		return err
	}
	for _, c := range m.Before[len(m.Before)-before:] {
		if err := write(c.Number, "- ", c.Text); err != nil {
			return printed, truncated, err
		}
		printed++
	}
	if err := write(m.Line, ": ", m.Text); err != nil {
		return printed, truncated, err
	}
	printed++
	for _, c := range m.After[:after] {
		if err := write(c.Number, "- ", c.Text); err != nil {
			return printed, truncated, err
		}
		printed++
	}
	return printed, truncated, nil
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
	res, findings, truncated, err := a.retrieveWithFindings(ctx, opt, client, store, resolved, selected)
	if err != nil {
		return a.fail(err)
	}
	rep := a.buildReport(resolved, selected, res.Jobs, findings, truncated)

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
	case FormatJSON:
		data, err := json.MarshalIndent(sum, "", "  ")
		if err != nil {
			a.errorf("rnv: cannot render JSON: %v", err)
			return
		}
		fmt.Fprintf(a.Stdout, "%s\n", data)
		return
	case FormatLLM:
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
