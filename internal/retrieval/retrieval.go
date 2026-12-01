// Package retrieval downloads job logs and records retrieval completeness.
package retrieval

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/runventory/rnv/internal/archive"
	"github.com/runventory/rnv/internal/cache"
	"github.com/runventory/rnv/internal/github"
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

// Result is the outcome for a set of jobs.
type Result struct {
	Jobs      []JobResult
	Total     int
	Retrieved int
	Status    State
	Warnings  []string
}

// Jobs returns results in the same order as the input jobs.

// Fetch retrieves the logs for jobs, using the cache unless Refresh is set.
func Fetch(ctx context.Context, c *github.Client, store *cache.Store, repo github.Repo, run github.Run, jobs []github.Job, opt Options) (*Result, error) {
	attempt := run.Attempt
	if attempt <= 0 {
		attempt = 1
	}
	res := &Result{Jobs: make([]JobResult, len(jobs)), Total: len(jobs)}

	sem := make(chan struct{}, opt.concurrency())
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	for i := range jobs {
		i := i
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			job := jobs[i]
			jr, err := fetchOne(ctx, c, store, repo, run, job, opt)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				mu.Lock()
				res.Jobs[i] = jr
				mu.Unlock()
				return
			}
			mu.Lock()
			res.Jobs[i] = jr
			mu.Unlock()
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if firstErr != nil {
		return nil, firstErr
	}

	res.summarize()
	return res, nil
}

func fetchOne(ctx context.Context, c *github.Client, store *cache.Store, repo github.Repo, run github.Run, job github.Job, opt Options) (JobResult, error) {
	attempt := run.Attempt
	if attempt <= 0 {
		attempt = 1
	}
	jr := JobResult{Job: job}

	if !opt.Refresh {
		data, rec, ok, err := store.LoadLog(repo, run.ID, attempt, job.ID)
		if err != nil {
			return jr, err
		}
		if ok && State(rec.State) != Partial {
			jr.State = State(rec.State)
			jr.Reason = rec.Reason
			jr.Bytes = int64(len(data))
			jr.Lines = rec.Lines
			jr.FromCache = true
			jr.FromArchive = rec.FromArchive
			jr.Empty = len(data) == 0
			jr.RetrievedAt = rec.RetrievedAt
			jr.Path = store.LogPath(repo, run.ID, attempt, job.ID)
			return jr, nil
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
			return jr, nil
		}
		if ctx.Err() != nil {
			return jr, ctx.Err()
		}
		jr.State = Failed
		jr.Reason = err.Error()
		return jr, nil
	}
	defer body.Close()

	tmpDir := filepath.Join(store.Root, "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return jr, err
	}
	tmp, err := os.CreateTemp(tmpDir, "log-*")
	if err != nil {
		return jr, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	maxBytes := opt.maxLogBytes()
	written, copyErr := io.Copy(tmp, io.LimitReader(body, maxBytes+1))
	closeErr := tmp.Close()
	if copyErr != nil {
		jr.State = Failed
		jr.Reason = "download interrupted: " + copyErr.Error()
		return jr, nil
	}
	if closeErr != nil {
		return jr, closeErr
	}
	if written > maxBytes {
		jr.State = Failed
		jr.Reason = fmt.Sprintf("log exceeds the %d byte limit; raise it or retrieve the job directly", maxBytes)
		return jr, nil
	}

	data, fromArchive, err := materialize(tmpPath)
	if err != nil {
		jr.State = Failed
		jr.Reason = err.Error()
		return jr, nil
	}

	jr.Bytes = int64(len(data))
	jr.Lines = CountLines(data)
	jr.Empty = len(data) == 0
	jr.FromArchive = fromArchive
	jr.State = Complete
	if !job.Complete() {
		jr.State = Partial
		jr.Reason = "job has not completed; the log is partial"
	}
	jr.RetrievedAt = time.Now().UTC()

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
	if err := store.SaveLog(repo, run.ID, attempt, rec, data); err != nil {
		jr.Reason = strings.TrimSpace(jr.Reason + " (not cached: " + err.Error() + ")")
		return jr, nil
	}
	jr.Path = store.LogPath(repo, run.ID, attempt, job.ID)
	return jr, nil
}

// materialize turns a downloaded body file into log bytes, reading ZIP log
// archives when that is what the server returned.
func materialize(path string) (data []byte, fromArchive bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	magic := make([]byte, 4)
	n, err := io.ReadFull(f, magic)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, false, err
	}
	isZip := n >= 4 && magic[0] == 'P' && magic[1] == 'K' &&
		((magic[2] == 0x03 && magic[3] == 0x04) || (magic[2] == 0x05 && magic[3] == 0x06))
	if !isZip {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, false, err
		}
		return raw, false, nil
	}
	files, err := archive.ReadZip(path, archive.DefaultLimits())
	if err != nil {
		return nil, true, err
	}
	var b strings.Builder
	for i, ef := range files {
		if i > 0 && !endsWithNewline(b.String()) {
			b.WriteByte('\n')
		}
		b.Write(ef.Data)
	}
	return []byte(b.String()), true, nil
}

func endsWithNewline(s string) bool {
	return strings.HasSuffix(s, "\n")
}

// CountLines counts log lines without altering content.
func CountLines(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	n := strings.Count(string(data), "\n")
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
		if j.State == Missing || j.State == Failed {
			r.Warnings = append(r.Warnings, fmt.Sprintf("%s: %s", j.Job.Name, j.Reason))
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
