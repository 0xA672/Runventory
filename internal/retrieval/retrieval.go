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
	"github.com/0xA672/rnv/internal/github"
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

// Options tune retrieval.
type Options struct {
	Concurrency int
	Refresh     bool
	MaxLogBytes int64
	Limits      archive.Limits
	Logf        func(format string, args ...any)
}

func (o Options) concurrency() int {
	n := o.Concurrency
	if n <= 0 {
		n = 4
	}
	if n > 8 {
		n = 8
	}
	if n > 1 {
		return n
	}
	return 1
}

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
			return nil, ctx.Err()
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			jr := fetchOne(ctx, c, store, repo, run, attempt, jobs[i], opt)
			mu.Lock()
			res.Jobs[i] = jr
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	res.summarize()
	return res, nil
}

func fetchOne(ctx context.Context, c *github.Client, store *cache.Store, repo github.Repo, run github.Run, attempt int, job github.Job, opt Options) JobResult {
	jr := JobResult{Job: job}

	if !opt.Refresh {
		rec, ok, err := store.LoadLogRecord(repo, run.ID, attempt, job.ID)
		if err != nil && opt.Logf != nil {
			opt.Logf("cache read failed for %s: %v", job.Name, err)
		}
		// Only a complete retrieval is a cache hit. Anything else (partial,
		// missing, failed, or a future/unknown state) is fetched again.
		if err == nil && ok && State(rec.State) == Complete {
			if _, statErr := os.Stat(store.LogPath(repo, run.ID, attempt, job.ID)); statErr == nil {
				jr.State = Complete
				jr.Reason = rec.Reason
				jr.Bytes = rec.Bytes
				jr.Lines = rec.Lines
				jr.FromCache = true
				jr.FromArchive = rec.FromArchive
				jr.Empty = rec.Bytes == 0
				jr.RetrievedAt = rec.RetrievedAt
				jr.Path = store.LogPath(repo, run.ID, attempt, job.ID)
				return jr
			}
		}
	}

	if opt.Logf != nil {
		opt.Logf("retrieving log for %s", job.Name)
	}
	body, err := c.DownloadJobLog(ctx, repo, job.ID)
	if err != nil {
		var ge *github.Error
		if errors.As(err, &ge) && ge.Kind == github.KindNotFound {
			jr.State = Missing
			jr.Reason = "no log available (expired retention, or the job produced none)"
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

	tmpDir := filepath.Join(store.Root, "tmp")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		jr.State = Failed
		jr.Reason = "cannot create download directory: " + err.Error()
		return jr
	}
	download, err := os.CreateTemp(tmpDir, "download-*")
	if err != nil {
		jr.State = Failed
		jr.Reason = "cannot create temporary file: " + err.Error()
		return jr
	}
	downloadPath := download.Name()
	defer os.Remove(downloadPath)

	maxBytes := opt.maxLogBytes()
	// Bound the compressed payload first; extracted size is bounded again
	// while streaming, so a small archive cannot expand past the cap.
	written, copyErr := io.Copy(download, io.LimitReader(body, maxBytes+1))
	closeErr := download.Close()
	if copyErr != nil {
		jr.State = Failed
		jr.Reason = "download interrupted: " + copyErr.Error()
		if ctx.Err() != nil {
			jr.Reason = "cancelled while downloading"
		}
		return jr
	}
	if closeErr != nil {
		jr.State = Failed
		jr.Reason = "download failed: " + closeErr.Error()
		return jr
	}
	if written > maxBytes {
		jr.State = Failed
		jr.Reason = fmt.Sprintf("log exceeds the %d byte limit; raise it or retrieve the job directly", maxBytes)
		return jr
	}

	stats, fromArchive, streamErr := streamToCache(downloadPath, store, repo, run, attempt, job, opt.limits(), maxBytes)
	if streamErr != nil {
		jr.State = Failed
		jr.Reason = streamErr.Error()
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

	rec := cache.LogRecord{
		JobID:       job.ID,
		JobName:     job.Name,
		State:       string(jr.State),
		Reason:      jr.Reason,
		Bytes:       jr.Bytes,
		Lines:       jr.Lines,
		RetrievedAt: jr.RetrievedAt,
		FromArchive: jr.FromArchive,
	}
	if err := store.SaveLogRecord(repo, run.ID, attempt, rec); err != nil && opt.Logf != nil {
		opt.Logf("could not cache record for %s: %v", job.Name, err)
	}
	return jr
}

type streamStats struct {
	bytes   int64
	lines   int
	limited bool
}

// streamToCache writes the log content to its final cache path in a single
// streaming pass, counting bytes and lines and enforcing maxBytes on the
// extracted content rather than on the compressed payload.
func streamToCache(src string, store *cache.Store, repo github.Repo, run github.Run, attempt int, job github.Job, lim archive.Limits, maxBytes int64) (streamStats, bool, error) {
	var stats streamStats

	srcFile, err := os.Open(src)
	if err != nil {
		return stats, false, err
	}
	magic := make([]byte, 4)
	n, readErr := io.ReadFull(srcFile, magic)
	isZip := n == 4 && magic[0] == 'P' && magic[1] == 'K' &&
		((magic[2] == 0x03 && magic[3] == 0x04) ||
			(magic[2] == 0x05 && magic[3] == 0x06) ||
			(magic[2] == 0x07 && magic[3] == 0x08))
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		srcFile.Close()
		return stats, false, readErr
	}
	if !isZip {
		if _, err := srcFile.Seek(0, io.SeekStart); err != nil {
			srcFile.Close()
			return stats, false, err
		}
	}

	logDir := store.LogDir(repo, run.ID, attempt)
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		srcFile.Close()
		return stats, false, err
	}
	out, err := os.CreateTemp(logDir, ".log-*")
	if err != nil {
		srcFile.Close()
		return stats, false, err
	}
	outPath := out.Name()
	committed := false
	defer func() {
		if !committed {
			out.Close()
			os.Remove(outPath)
		}
	}()

	bw := bufio.NewWriterSize(out, 1<<20)
	counter := &countWriter{w: bw, max: maxBytes}
	if isZip {
		srcFile.Close()
		if _, extractErr := archive.ExtractTo(counter, src, lim); extractErr != nil {
			if errors.Is(extractErr, errTooLarge) {
				stats.limited = true
				return stats, true, nil
			}
			return stats, true, extractErr
		}
	} else {
		if _, copyErr := io.Copy(counter, srcFile); copyErr != nil {
			srcFile.Close()
			if errors.Is(copyErr, errTooLarge) {
				stats.limited = true
				return stats, false, nil
			}
			return stats, false, copyErr
		}
		srcFile.Close()
	}
	if err := bw.Flush(); err != nil {
		return stats, isZip, err
	}
	if err := out.Sync(); err != nil {
		return stats, isZip, err
	}
	if err := out.Close(); err != nil {
		return stats, isZip, err
	}
	if err := os.Rename(outPath, store.LogPath(repo, run.ID, attempt, job.ID)); err != nil {
		return stats, isZip, err
	}
	committed = true

	stats.bytes = counter.bytes
	stats.lines = counter.lineCount()
	return stats, isZip, nil
}

var errTooLarge = errors.New("log exceeds configured limit")

// countWriter counts bytes and newlines and refuses to exceed max bytes.
type countWriter struct {
	w     io.Writer
	max   int64
	bytes int64
	lines int
	last  byte
}

func (c *countWriter) Write(p []byte) (int, error) {
	if c.max > 0 && c.bytes+int64(len(p)) > c.max {
		return 0, errTooLarge
	}
	n, err := c.w.Write(p)
	if n > 0 {
		c.bytes += int64(n)
		c.lines += bytes.Count(p[:n], []byte{'\n'})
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
	retrieved, complete := 0, 0
	for _, j := range r.Jobs {
		switch j.State {
		case Complete:
			retrieved++
			complete++
		case Partial:
			retrieved++
		}
	}
	r.Retrieved = retrieved
	switch {
	case r.Total == 0:
		r.Status = Complete
	case complete == r.Total:
		r.Status = Complete
	case retrieved == 0:
		r.Status = Failed
	default:
		r.Status = Partial
	}
}

// Describe is a one-line retrieval summary for terminals and reports.
func (r *Result) Describe() string {
	return fmt.Sprintf("%d / %d available jobs retrieved", r.Retrieved, r.Total)
}
