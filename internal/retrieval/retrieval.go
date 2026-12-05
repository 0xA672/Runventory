// Package retrieval downloads job logs and records retrieval completeness.
package retrieval

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/0xA672/rnv/internal/archive"
	"github.com/0xA672/rnv/internal/cache"
	"github.com/0xA672/rnv/internal/fsutil"
	"github.com/0xA672/rnv/internal/github"
	"github.com/0xA672/rnv/internal/inspection"
	"github.com/0xA672/rnv/internal/parallel"
	"github.com/0xA672/rnv/internal/textsafe"
)

// State is the retrieval outcome for one job or for a whole report. It is
// deliberately independent of the CI conclusion.
type State string

const (
	// Complete means the full available log was retrieved.
	Complete State = "complete"
	// Partial means a retrieval succeeded but the content may be incomplete,
	// for example because the job is still running.
	Partial State = "partial"
	// Missing means the server has no log for the job (expired or never written).
	Missing State = "missing"
	// Failed means retrieval was attempted and failed.
	Failed State = "failed"
)

// Retrieved reports whether the job produced usable log content.
func (s State) Retrieved() bool { return s == Complete || s == Partial }

// missingTTL bounds how long a recorded miss is trusted without re-checking. A
// completed job's log is immutable, so a miss cannot become a hit except within
// this window (a job that finishes and whose log appears late); --refresh
// bypasses it entirely. Ten minutes trades a little staleness for not re-issuing
// a redirect+404 per expired log on every report regeneration.
const missingTTL = 10 * time.Minute

// normalizeState maps a record's state string to a known State. The record is
// written only by this code, but a torn or version-skewed file could carry an
// unknown value; on a 304 that degrades to Partial — the bytes are unchanged but
// their completeness is unknown, which is exactly Partial's meaning. It never
// promotes to Complete.
func normalizeState(s string) State {
	switch State(s) {
	case Complete, Partial, Missing, Failed:
		return State(s)
	default:
		return Partial
	}
}

// lineIndexConsistent reports whether the record's sparse line index agrees with
// the independently recorded line total and byte size. Both are computed from
// the same stream during the write, so a torn cache file that flips one field is
// detectable: an entry naming a line past the total, an offset past the body, or
// more entries than there are lines cannot be right. This is the load-time
// complement to the split's own offset and first-entry checks.
func lineIndexConsistent(rec cache.LogRecord) bool {
	if len(rec.LineIndex) == 0 {
		return true
	}
	if rec.Lines <= 0 || rec.Bytes <= 0 {
		return false
	}
	// Each entry names a distinct line >= 2, so there can be at most Lines-1 of
	// them, and the last entry's line cannot exceed the total.
	if int64(len(rec.LineIndex)) > int64(rec.Lines)-1 {
		return false
	}
	last := rec.LineIndex[len(rec.LineIndex)-1]
	return last.Line <= int64(rec.Lines) && last.Offset < rec.Bytes
}

// Options tune retrieval.
type Options struct {
	Concurrency int
	Refresh     bool
	MaxLogBytes int64
	Limits      archive.Limits
	Logf        func(format string, args ...any)
	// OnResult, when set, is called as each job's result becomes available,
	// while other downloads are still in flight. It is invoked from multiple
	// goroutines, so it must be safe for concurrent use. The log file it names
	// is already committed, so the callback may read it. No callback fires
	// after Fetch returns: Fetch waits for every in-flight download (and its
	// callback) before returning, including on cancellation, so a callback
	// never races the caller reading the results.
	OnResult func(JobResult)
}

func (o Options) concurrency() int { return parallel.Workers(o.Concurrency) }

func (o Options) maxLogBytes() int64 {
	if o.MaxLogBytes <= 0 {
		return 256 << 20
	}
	return o.MaxLogBytes
}

// limits bounds archive processing and never allows an extracted total larger
// than the byte cap the caller configured.
func (o Options) limits() archive.Limits {
	lim := o.Limits
	max := o.maxLogBytes()
	if lim.MaxEntries <= 0 {
		lim = archive.DefaultLimits()
	}
	if lim.MaxFileBytes <= 0 || lim.MaxFileBytes > max {
		lim.MaxFileBytes = max
	}
	if lim.MaxTotalBytes <= 0 || lim.MaxTotalBytes > max {
		lim.MaxTotalBytes = max
	}
	return lim
}

// JobResult is the retrieval outcome for one job.
type JobResult struct {
	Job         github.Job
	State       State
	Reason      string
	Bytes       int64
	Lines       int
	FromCache   bool
	FromArchive bool
	Empty       bool
	RetrievedAt time.Time
	// Path is the cached log file, empty when nothing was stored.
	Path string
	// LineIndex is the sparse line index recorded while the log was written
	// (see inspection.LineIndexBuilder). It lets a chunked scan of a large log
	// find line-aligned boundaries without a second pass over the file. Empty
	// for a log cached before the index existed.
	LineIndex []inspection.LineIndexEntry
}

// Result is the outcome for a set of jobs. Warnings are derived from the
// per-job states by the report layer so there is a single source of truth.
type Result struct {
	Jobs      []JobResult
	Total     int
	Retrieved int
	Status    State
}

func attemptOf(run github.Run) int {
	if run.Attempt <= 0 {
		return 1
	}
	return run.Attempt
}

// Fetch retrieves the logs for jobs, using the cache unless Refresh is set.
// Only cancellation is returned as an error: per-job failures are recorded in
// the corresponding JobResult so one bad job cannot discard the others.
//
// On cancellation the result is partial, not discarded: it holds every job that
// completed before the cancel (the same JobResult values the OnResult callbacks
// already saw), and a non-nil error means exactly that — mirroring the
// inspection package's "accumulated so far + ctx.Err()" contract, so a caller
// can keep the "these jobs are already cached" information instead of
// re-deriving it. Jobs that were never started have a zero State. Fetch always
// waits for in-flight downloads and their callbacks before returning, including
// on cancellation.
func Fetch(ctx context.Context, c *github.Client, store *cache.Store, repo github.Repo, run github.Run, jobs []github.Job, opt Options) (*Result, error) {
	attempt := attemptOf(run)
	res := &Result{Jobs: make([]JobResult, len(jobs)), Total: len(jobs)}

	sem := make(chan struct{}, opt.concurrency())
	var (
		wg sync.WaitGroup
		mu sync.Mutex
	)
	for i := range jobs {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			res.summarize()
			return res, ctx.Err()
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			jr := fetchOne(ctx, c, store, repo, run, attempt, jobs[i], opt)
			mu.Lock()
			res.Jobs[i] = jr
			mu.Unlock()
			if opt.OnResult != nil {
				opt.OnResult(jr)
			}
		}(i)
	}
	wg.Wait()
	res.summarize()
	if err := ctx.Err(); err != nil {
		return res, err
	}
	return res, nil
}

func fetchOne(ctx context.Context, c *github.Client, store *cache.Store, repo github.Repo, run github.Run, attempt int, job github.Job, opt Options) JobResult {
	jr := JobResult{Job: job}
	logPath := store.LogPath(repo, run.ID, attempt, job.ID)

	// The record is loaded even when refreshing: it carries the body validator
	// that lets an unchanged log cost a 304 instead of a full transfer.
	rec, haveRec, recErr := store.LoadLogRecord(repo, run.ID, attempt, job.ID)
	if recErr != nil && opt.Logf != nil {
		opt.Logf("cache read failed for %s: %v", textsafe.OneLine(job.Name), recErr)
	}
	bodyCached := false
	if recErr == nil && haveRec {
		if _, statErr := os.Stat(logPath); statErr == nil {
			bodyCached = true
		}
	}
	// fromRecord reports what the cache already knows, for a hit or a 304.
	fromRecord := func(state State) JobResult {
		jr.State = state
		jr.Reason = rec.Reason
		jr.Bytes = rec.Bytes
		jr.Lines = rec.Lines
		jr.FromCache = true
		jr.FromArchive = rec.FromArchive
		jr.Empty = rec.Bytes == 0
		jr.RetrievedAt = rec.RetrievedAt
		jr.Path = logPath
		jr.LineIndex = rec.LineIndex
		// The index is trusted only after it agrees with the record's independent
		// line total and byte size. A torn or version-skewed record that flips one
		// field is caught here, and the chunked scan falls back to a counting
		// split rather than reporting wrong line numbers.
		if !lineIndexConsistent(rec) {
			jr.LineIndex = nil
			if opt.Logf != nil {
				opt.Logf("line index for %s is inconsistent with its record; using a counting split", textsafe.OneLine(job.Name))
			}
		}
		return jr
	}
	// Only a complete retrieval is a cache hit. Anything else (partial, missing,
	// failed, or a future/unknown state) is fetched again.
	if !opt.Refresh && bodyCached && State(rec.State) == Complete {
		return fromRecord(Complete)
	}
	// A recent miss is negatively cached: a report regenerated in a loop must not
	// re-issue the redirect+404 for every expired log. Only a typed 404 is cached
	// (other failures are Failed and re-attempted), only within the TTL, and
	// --refresh bypasses it. RetrievedAt is carried so the staleness is visible.
	if !opt.Refresh && recErr == nil && haveRec && State(rec.State) == Missing &&
		!rec.RetrievedAt.IsZero() && time.Since(rec.RetrievedAt) < missingTTL {
		jr.State = Missing
		jr.Reason = rec.Reason
		jr.FromCache = true
		jr.RetrievedAt = rec.RetrievedAt
		jr.Empty = true
		return jr
	}

	if opt.Logf != nil {
		opt.Logf("retrieving log for %s", textsafe.OneLine(job.Name))
	}
	validator := ""
	if bodyCached && rec.BodyETag != "" {
		validator = rec.BodyETag
	}
	body, bodyETag, notModified, err := c.DownloadJobLogConditional(ctx, repo, job.ID, validator)
	if notModified {
		// A 304 means the bytes are unchanged; the record's state still describes
		// them. An unknown/future state string is normalized to Partial (content
		// may be incomplete) rather than copied verbatim into a result that claims
		// a Path. The state is never promoted to Complete on a 304.
		state := normalizeState(rec.State)
		jr := fromRecord(state)
		if state == Partial {
			if State(rec.State) != Partial {
				jr.Reason = "cached log state is unknown; treating unchanged content as partial"
			} else if job.Complete() {
				// The record's reason asserted the job was still running; the fresh
				// job may now be complete. Do not assert a job status the record
				// cannot know — the content really is the partial one (304).
				jr.Reason = "log unchanged since last retrieval, when the job had not completed"
			}
		}
		return jr
	}
	if err != nil {
		var ge *github.Error
		if errors.As(err, &ge) && ge.Kind == github.KindNotFound {
			jr.State = Missing
			jr.Reason = "no log available (expired retention, or the job produced none)"
			jr.RetrievedAt = time.Now().UTC()
			// Record the miss so the next invocation within the TTL is a cache hit
			// instead of another round trip. A completed job's log is immutable, so
			// this cannot mask a newly-appearing log except within the TTL window.
			miss := cache.LogRecord{
				JobID:       job.ID,
				JobName:     job.Name,
				State:       string(Missing),
				Reason:      jr.Reason,
				RetrievedAt: jr.RetrievedAt,
			}
			if saveErr := store.SaveLogRecord(repo, run.ID, attempt, miss); saveErr != nil && opt.Logf != nil {
				opt.Logf("could not record missing log for %s: %v", textsafe.OneLine(job.Name), saveErr)
			}
			return jr
		}
		jr.State = Failed
		jr.Reason = err.Error()
		if ctx.Err() != nil {
			jr.Reason = "cancelled while downloading"
		}
		return jr
	}
	defer body.Close()

	logDir := store.LogDir(repo, run.ID, attempt)
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		jr.State = Failed
		jr.Reason = "cannot create log directory: " + err.Error()
		return jr
	}

	maxBytes := opt.maxLogBytes()
	staged, stats, fromArchive, err := stageLog(body, store.Root, logDir, opt.limits(), maxBytes)
	if staged != "" {
		// Until the record exists and the file is renamed into place, a staged
		// body is nobody's data: drop it on every path that does not commit.
		defer os.Remove(staged)
	}
	if err != nil {
		jr.State = Failed
		jr.Reason = err.Error()
		if ctx.Err() != nil {
			jr.Reason = "cancelled while downloading"
		}
		return jr
	}
	if stats.limited {
		jr.State = Failed
		jr.Reason = fmt.Sprintf("log exceeds the %d byte limit; raise it or retrieve the job directly", maxBytes)
		return jr
	}

	jr.Bytes = stats.bytes
	jr.Lines = stats.lines
	jr.Empty = stats.bytes == 0
	jr.FromArchive = fromArchive
	jr.State = Complete
	if !job.Complete() {
		jr.State = Partial
		jr.Reason = "job has not completed; the log is partial"
	}
	jr.RetrievedAt = time.Now().UTC()
	jr.Path = store.LogPath(repo, run.ID, attempt, job.ID)

	jr.LineIndex = stats.index
	rec = cache.LogRecord{
		JobID:       job.ID,
		JobName:     job.Name,
		State:       string(jr.State),
		Reason:      jr.Reason,
		Bytes:       jr.Bytes,
		Lines:       jr.Lines,
		RetrievedAt: jr.RetrievedAt,
		FromArchive: jr.FromArchive,
		BodyETag:    bodyETag,
		LineIndex:   stats.index,
	}
	// The record is written first and the body renamed into place second. That
	// order makes the intermediate state "record without body", which cache
	// reads already treat as a miss, instead of "body without record", which a
	// concurrent prune is entitled to reap.
	if err := store.SaveLogRecord(repo, run.ID, attempt, rec); err != nil {
		jr.State = Failed
		jr.Reason = "cannot record retrieved log: " + err.Error()
		jr.Path = ""
		return jr
	}
	if err := os.Rename(staged, jr.Path); err != nil {
		// Leaving the record claiming success would show up next run as a hit
		// whose body is gone; record the failure instead.
		rec.State = string(Failed)
		rec.Reason = "cannot commit log: " + err.Error()
		if saveErr := store.SaveLogRecord(repo, run.ID, attempt, rec); saveErr != nil && opt.Logf != nil {
			opt.Logf("could not mark %s as failed: %v", textsafe.OneLine(job.Name), saveErr)
		}
		jr.State = Failed
		jr.Reason = rec.Reason
		jr.Path = ""
		return jr
	}
	// The staged file was fsynced before the rename, and SaveLogRecord fsyncs the
	// record and its directory entry. Fsync the log directory too so the rename
	// itself survives a crash: otherwise a crash could lose the body's directory
	// entry while the record persists, leaving a record-without-body that the next
	// run treats as a miss and refetches. Best effort — some platforms (Windows)
	// cannot fsync a directory, and the record-first ordering already makes the
	// dangerous direction (body without record) impossible.
	_ = fsutil.SyncDir(logDir)
	return jr
}

type streamStats struct {
	bytes   int64
	lines   int
	limited bool
	// index is the sparse line index built while the bytes were written.
	index []inspection.LineIndexEntry
}

// zipMagicLen is how many bytes identify a ZIP payload.
const zipMagicLen = 4

// isZipMagic reports whether a payload prefix is a ZIP local-file, empty-archive
// or spanned marker.
func isZipMagic(head []byte, n int) bool {
	if n < zipMagicLen || len(head) < zipMagicLen {
		return false
	}
	return head[0] == 'P' && head[1] == 'K' &&
		((head[2] == 0x03 && head[3] == 0x04) ||
			(head[2] == 0x05 && head[3] == 0x06) ||
			(head[2] == 0x07 && head[3] == 0x08))
}

// stageLog streams the downloaded payload into a staging file inside the log
// directory and reports what it contained. Nothing is renamed into place here:
// the caller writes the record first, so a crash can leave a record without a
// body (a documented miss) but never a body without a record, which a
// concurrent prune is entitled to reap.
//
// A plain log is written exactly once — network straight to its staging file,
// with no intermediate copy in tmp/. Only an archive needs the payload on disk,
// because a ZIP has to be reopened to be extracted.
func stageLog(body io.Reader, root, logDir string, lim archive.Limits, maxBytes int64) (staged string, stats streamStats, fromArchive bool, err error) {
	br := bufio.NewReaderSize(body, 64<<10)
	head, peekErr := br.Peek(zipMagicLen)
	if peekErr != nil && !errors.Is(peekErr, io.EOF) && !errors.Is(peekErr, bufio.ErrBufferFull) {
		return "", stats, false, fmt.Errorf("download interrupted: %w", peekErr)
	}
	// A payload shorter than the magic is trivially not an archive; isZipMagic
	// reports false for it, so a 1-3 byte log still lands verbatim.
	if !isZipMagic(head, len(head)) {
		path, plainStats, plainErr := withStagedLog(logDir, maxBytes, func(w io.Writer) error {
			buf := fsutil.GetBuffer()
			defer fsutil.PutBuffer(buf)
			_, copyErr := io.CopyBuffer(w, br, buf)
			return copyErr
		})
		return path, plainStats, false, plainErr
	}

	payload, payloadErr := downloadToTemp(br, root, maxBytes)
	if payloadErr != nil {
		if errors.Is(payloadErr, errTooLarge) {
			return "", streamStats{limited: true}, true, nil
		}
		return "", stats, true, payloadErr
	}
	defer os.Remove(payload)
	path, archiveStats, archiveErr := withStagedLog(logDir, maxBytes, func(w io.Writer) error {
		_, extractErr := archive.ExtractTo(w, payload, lim)
		return extractErr
	})
	return path, archiveStats, true, archiveErr
}

// withStagedLog creates a staging file in logDir, lets produce fill it while the
// extracted byte cap is enforced, and returns the file's path. On any failure
// the partial file is removed: only a fully flushed, synced staging file is
// worth handing back.
func withStagedLog(logDir string, maxBytes int64, produce func(io.Writer) error) (string, streamStats, error) {
	var stats streamStats
	out, err := createLogFile(logDir)
	if err != nil {
		return "", stats, fmt.Errorf("cannot create temporary file: %w", err)
	}
	path := out.Name()
	complete := false
	defer func() {
		if !complete {
			out.Close()
			os.Remove(path)
		}
	}()

	bw := bufio.NewWriterSize(out, 1<<20)
	counter := &countWriter{w: bw, max: maxBytes, index: inspection.NewLineIndexBuilder(inspection.LineIndexStep)}
	if prodErr := produce(counter); prodErr != nil {
		if errors.Is(prodErr, errTooLarge) {
			// The cap is a configuration outcome, not a failure to report as a
			// transport error; the caller words it for the user.
			return "", streamStats{limited: true}, nil
		}
		return "", stats, prodErr
	}
	if err := bw.Flush(); err != nil {
		return "", stats, fmt.Errorf("cannot write log: %w", err)
	}
	// Sync the file's contents before the rename so a rename onto a half-written
	// file cannot leave a truncated log that looks complete. This makes the body
	// durable; the caller fsyncs the directory after the rename to make the rename
	// itself durable (a file sync alone does not persist the directory entry).
	if err := out.Sync(); err != nil {
		return "", stats, fmt.Errorf("cannot flush log to disk: %w", err)
	}
	if err := out.Close(); err != nil {
		return "", stats, fmt.Errorf("cannot close log: %w", err)
	}
	complete = true
	stats.bytes = counter.bytes
	stats.lines = counter.lineCount()
	stats.index = counter.index.Entries()
	return path, stats, nil
}

// downloadToTemp buffers the compressed archive payload in tmp/. It is the only
// path that still needs a temporary copy, because a ZIP must be reopenable; the
// extracted content — not the payload — is what gets staged for the cache.
func downloadToTemp(src io.Reader, root string, maxBytes int64) (string, error) {
	tmpDir := filepath.Join(root, "tmp")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return "", fmt.Errorf("cannot create download directory: %w", err)
	}
	f, err := os.CreateTemp(tmpDir, "download-*")
	if err != nil {
		return "", fmt.Errorf("cannot create temporary file: %w", err)
	}
	path := f.Name()
	buf := fsutil.GetBuffer()
	// Bound the compressed payload first; the extracted size is bounded again
	// while streaming, so a small archive cannot expand past the cap.
	written, copyErr := io.CopyBuffer(f, io.LimitReader(src, maxBytes+1), buf)
	fsutil.PutBuffer(buf)
	closeErr := f.Close()
	if copyErr != nil {
		os.Remove(path)
		return "", fmt.Errorf("download interrupted: %w", copyErr)
	}
	if closeErr != nil {
		os.Remove(path)
		return "", fmt.Errorf("download failed: %w", closeErr)
	}
	if written > maxBytes {
		os.Remove(path)
		return "", errTooLarge
	}
	return path, nil
}

// createLogFile makes the temporary file the log is streamed into. It is a
// variable so tests can force a failure.
var createLogFile = func(dir string) (*os.File, error) {
	return os.CreateTemp(dir, ".log-*")
}

var errTooLarge = errors.New("log exceeds configured limit")

// countWriter counts bytes and newlines, builds the sparse line index, and
// refuses to exceed max bytes.
type countWriter struct {
	w     io.Writer
	max   int64
	bytes int64
	lines int
	last  byte
	index *inspection.LineIndexBuilder
}

// newlineSeq is the needle for counting lines. Declared once so a per-Write
// count does not allocate a slice for a single byte.
var newlineSeq = []byte{'\n'}

// Write counts only the bytes actually written, p[:n], so a short write keeps
// the byte count, line count and index consistent with what reached the file.
// It relies on the io.Writer contract: a writer returning n < len(p) must return
// a non-nil error. A writer that violates that (short write, nil error) would
// under-count silently; that is a broken writer, not a case worth defensive code
// here, and the callers (bufio.Writer, the archive extractor) honor the contract.
func (c *countWriter) Write(p []byte) (int, error) {
	if c.max > 0 && c.bytes+int64(len(p)) > c.max {
		return 0, errTooLarge
	}
	n, err := c.w.Write(p)
	if n > 0 {
		c.bytes += int64(n)
		if c.index != nil {
			c.lines += int(c.index.Add(p[:n]))
		} else {
			c.lines += bytes.Count(p[:n], newlineSeq)
		}
		c.last = p[n-1]
	}
	return n, err
}

func (c *countWriter) lineCount() int {
	if c.bytes == 0 {
		return 0
	}
	if c.last != '\n' {
		return c.lines + 1
	}
	return c.lines
}

// CountLines counts log lines without altering content or copying the buffer.
func CountLines(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	n := bytes.Count(data, []byte{'\n'})
	if data[len(data)-1] != '\n' {
		n++
	}
	return n
}

func (r *Result) summarize() {
	r.Status = OverallState(r.Jobs)
	retrieved := 0
	for _, j := range r.Jobs {
		if j.State.Retrieved() {
			retrieved++
		}
	}
	r.Retrieved = retrieved
}

// OverallState derives the aggregate retrieval status from a set of per-job
// results. It is the single source of truth for the report's retrieval
// status: both [Result.summarize] and the report builder delegate here, so
// the two cannot disagree about what "partial" or "complete" means.
func OverallState(results []JobResult) State {
	if len(results) == 0 {
		return Complete
	}
	complete, retrieved := 0, 0
	for _, j := range results {
		switch j.State {
		case Complete:
			complete++
			retrieved++
		case Partial:
			retrieved++
		}
	}
	switch {
	case complete == len(results):
		return Complete
	case retrieved > 0:
		return Partial
	default:
		return Failed
	}
}

// Describe is a one-line retrieval summary for terminals and reports.
func (r *Result) Describe() string {
	return fmt.Sprintf("%d / %d available jobs retrieved", r.Retrieved, r.Total)
}
