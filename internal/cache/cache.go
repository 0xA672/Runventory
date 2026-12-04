// Package cache stores run metadata and retrieved logs locally.
package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/0xA672/rnv/internal/fsutil"
	"github.com/0xA672/rnv/internal/github"
	"github.com/0xA672/rnv/internal/inspection"
	"github.com/0xA672/rnv/internal/parallel"
)

// Version is part of the on-disk layout. Bumping it invalidates old entries.
// v2: path components are case-folded and charset-filtered.
// v3: components keep unicode letters/digits and gain a digest suffix when the
// sanitized form is lossy or longer than maxComponentBytes.
// v4: the digest suffix widened from 32 to 64 bits. The mapping is documented
// as injective, and 8 hex chars makes a collision likely on a large shared
// cache: two repositories sharing one directory would silently serve each
// other's runs and logs, the exact cross-contamination this layout prevents.
// Widening changes the path, so old entries become unreachable and age out.
// v5: only an already-canonical component ([a-z0-9._-], no trailing dot, not
// reserved, within the byte limit) maps to itself; everything else is bound to
// the original's digest. Case folding is not injective (İ folds to i, the
// Kelvin sign to k), so the old "lowercase and compare" lossiness test let two
// distinct names share a directory. The new mapping is injective by
// construction: identity on the canonical set, name-<digest> elsewhere.
const Version = "v5"

// Store is a local cache rooted at a directory.
type Store struct {
	Root string
}

// DefaultDir returns the cache directory: the override, then RNV_CACHE_DIR,
// then the OS user cache directory.
func DefaultDir(override string) (string, error) {
	if v := strings.TrimSpace(override); v != "" {
		return v, nil
	}
	if v := strings.TrimSpace(os.Getenv("RNV_CACHE_DIR")); v != "" {
		return v, nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("cannot determine cache directory: %w", err)
	}
	return filepath.Join(base, "rnv"), nil
}

// New returns a store rooted at root.
func New(root string) *Store { return &Store{Root: root} }

// sanitizeCache memoizes sanitize. Every RunDir, LogDir, LogPath and runFile
// call resolves two components, and the lossy branch costs a SHA-256 each time,
// while the inputs are a small and stable set (an owner and a repository name).
// The map therefore stays tiny, and a hit is a single map load.
//
// It is process-global and never evicted, which is right for a CLI whose inputs
// are a handful of repository names. A long-lived process that embedded this
// package and resolved unbounded, user-supplied names would need it bounded.
var sanitizeCache sync.Map // string -> string

func sanitize(part string) string {
	if cached, ok := sanitizeCache.Load(part); ok {
		return cached.(string)
	}
	s := sanitizeUncached(part)
	sanitizeCache.Store(part, s)
	return s
}

// isCanonicalComponent reports whether part is already a safe path component:
// only [a-z0-9._-], no trailing dot, not a Windows reserved name, and within
// the byte limit. Such a part maps to itself; anything else is bound to its
// digest, which is what makes sanitize injective.
func isCanonicalComponent(part string) bool {
	if part == "" || len(part) > maxComponentBytes {
		return false
	}
	// Windows silently drops trailing dots, so "repo." and "repo" would
	// otherwise alias one directory.
	if strings.HasSuffix(part, ".") {
		return false
	}
	if strings.Trim(part, ".") == "" {
		// "", ".", ".." and friends name nothing and could traverse.
		return false
	}
	if fsutil.IsWindowsReservedName(part) {
		return false
	}
	for _, r := range part {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

func sanitizeUncached(part string) string {
	if isCanonicalComponent(part) {
		return part
	}
	var b strings.Builder
	for _, r := range part {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.':
			b.WriteRune(r)
		case unicode.IsLetter(r), unicode.IsDigit(r):
			// Preserve letters and digits outside ASCII in the readable prefix:
			// the digest suffix is what keeps distinct names apart, not this.
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	s := strings.ToLower(strings.TrimRight(b.String(), "."))
	if strings.Trim(s, ".") == "" {
		// "", ".", ".." and friends name nothing and could traverse.
		return "_" + shortHash(part)
	}
	if fsutil.IsWindowsReservedName(s) {
		s = "_" + s
	}
	// The component is not already canonical, so it is bound to the original's
	// digest: two distinct names can never share a directory, and every
	// component stays within filesystem limits.
	return shortenWithHash(s, shortHash(part))
}

const (
	// maxComponentBytes keeps a single path component well under NAME_MAX (255)
	// and leaves room for the hash suffix and the cache path above it.
	maxComponentBytes = 64
	// hashHexLen is 64 bits. The digest stands in for the original name when
	// the sanitized form is lossy, so distinct names must not collide: at 32
	// bits a shared CI cache with a few tens of thousands of runs starts
	// aliasing repositories. 47 bytes of name budget remain after "-"+digest.
	hashHexLen = 16
)

// shortHash returns a short, stable hex digest of part.
func shortHash(part string) string {
	sum := sha256.Sum256([]byte(part))
	return hex.EncodeToString(sum[:])[:hashHexLen]
}

// shortenWithHash appends "-<hash>" to s, trimming s first so the result fits
// maxComponentBytes without cutting a multi-byte rune in half.
func shortenWithHash(s, hash string) string {
	suffix := "-" + hash
	budget := maxComponentBytes - len(suffix)
	if len(s) > budget {
		s = s[:budget]
		for len(s) > 0 && !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return s + suffix
}

// RunDir is the directory holding one attempt of a run.
func (s *Store) RunDir(repo github.Repo, runID int64, attempt int) string {
	if attempt <= 0 {
		attempt = 1
	}
	return filepath.Join(s.Root, Version, sanitize(repo.Owner), sanitize(repo.Name),
		fmt.Sprintf("%d-%d", runID, attempt))
}

func (s *Store) runFile(repo github.Repo, runID int64, attempt int, name string) string {
	return filepath.Join(s.RunDir(repo, runID, attempt), name)
}

// LogPath is the cache location for a job log.
func (s *Store) LogPath(repo github.Repo, runID int64, attempt int, jobID int64) string {
	return filepath.Join(s.RunDir(repo, runID, attempt), "jobs", fmt.Sprintf("%d.log", jobID))
}

func readJSON(path string, v any) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return false, fmt.Errorf("corrupt cache file %s: %w", path, err)
	}
	return true, nil
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, append(data, '\n'))
}

// RunEntry is cached run metadata.
type RunEntry struct {
	CachedAt time.Time  `json:"cached_at"`
	// ETag is the response validator for a conditional re-fetch; empty when the
	// server offered none.
	ETag string     `json:"etag,omitempty"`
	Run  github.Run `json:"run"`
}

// ErrRunNotComplete is returned when metadata for a run that has not finished is
// offered for caching. Only a completed run's metadata is final, so caching it
// is the only way a cache hit can never be stale.
var ErrRunNotComplete = errors.New("refusing to cache metadata for a run that has not completed")

func checkCacheable(run github.Run) error {
	if run.ID == 0 {
		return errors.New("cannot cache run with no ID")
	}
	if !run.Complete() {
		return fmt.Errorf("%w: run %d has status %q", ErrRunNotComplete, run.ID, run.Status)
	}
	return nil
}

// SaveRun caches run metadata for a repository.
func (s *Store) SaveRun(repo github.Repo, run github.Run) error {
	return s.SaveRunWithETag(repo, run, "")
}

// SaveRunWithETag caches run metadata together with the response validator, so a
// later fetch can be a conditional request that costs a 304 instead of the body.
func (s *Store) SaveRunWithETag(repo github.Repo, run github.Run, etag string) error {
	if err := checkCacheable(run); err != nil {
		return err
	}
	if err := writeJSON(s.runFile(repo, run.ID, run.Attempt, "run.json"),
		RunEntry{CachedAt: time.Now().UTC(), ETag: etag, Run: run}); err != nil {
		return err
	}
	s.invalidateIndex()
	return nil
}

// LoadRun reads cached run metadata.
func (s *Store) LoadRun(repo github.Repo, runID int64, attempt int) (github.Run, bool, error) {
	run, _, ok, err := s.LoadRunWithETag(repo, runID, attempt)
	return run, ok, err
}

// LoadRunWithETag reads cached run metadata and the ETag it was stored with.
func (s *Store) LoadRunWithETag(repo github.Repo, runID int64, attempt int) (github.Run, string, bool, error) {
	var entry RunEntry
	ok, err := readJSON(s.runFile(repo, runID, attempt, "run.json"), &entry)
	if err != nil || !ok {
		return github.Run{}, "", false, err
	}
	return entry.Run, entry.ETag, true, nil
}

// JobsEntry is cached job metadata.
type JobsEntry struct {
	CachedAt time.Time    `json:"cached_at"`
	Jobs     []github.Job `json:"jobs"`
}

// SaveJobs caches job metadata for an attempt. The run carries the attempt and
// the completion state the cache key and the invariant depend on.
func (s *Store) SaveJobs(repo github.Repo, run github.Run, jobs []github.Job) error {
	if err := checkCacheable(run); err != nil {
		return err
	}
	attempt := run.Attempt
	if attempt <= 0 {
		attempt = 1
	}
	if err := writeJSON(s.runFile(repo, run.ID, attempt, "jobs.json"),
		JobsEntry{CachedAt: time.Now().UTC(), Jobs: jobs}); err != nil {
		return err
	}
	s.invalidateIndex()
	return nil
}

// LoadJobs reads cached job metadata.
func (s *Store) LoadJobs(repo github.Repo, runID int64, attempt int) ([]github.Job, bool, error) {
	jobs, _, ok, err := s.LoadJobsWithTime(repo, runID, attempt)
	return jobs, ok, err
}

// LoadJobsWithTime reads cached job metadata and reports when it was cached, so
// a caller can tell the user how stale a cache hit is.
func (s *Store) LoadJobsWithTime(repo github.Repo, runID int64, attempt int) ([]github.Job, time.Time, bool, error) {
	var entry JobsEntry
	ok, err := readJSON(s.runFile(repo, runID, attempt, "jobs.json"), &entry)
	if err != nil || !ok {
		return nil, time.Time{}, false, err
	}
	return entry.Jobs, entry.CachedAt, true, nil
}

// LogRecord describes a cached log without reading it.
type LogRecord struct {
	JobID       int64     `json:"job_id"`
	JobName     string    `json:"job_name"`
	State       string    `json:"state"`
	Reason      string    `json:"reason,omitempty"`
	Bytes       int64     `json:"bytes"`
	Lines       int       `json:"lines"`
	RetrievedAt time.Time `json:"retrieved_at"`
	FromArchive bool      `json:"from_archive"`
	// BodyETag is the response validator for the stored body. A finished job's
	// log never changes, and a running one changes rarely, so a re-check can
	// answer 304 instead of transferring the archive again. Empty when the
	// server offered none, in which case retrieval simply re-downloads.
	BodyETag string `json:"body_etag,omitempty"`
	// LineIndex is the sparse line index of the stored body, recorded while it
	// was downloaded. A chunked scan uses it to find line-aligned boundaries
	// without a second pass over the log. Absent in records written before the
	// index existed, and for a log that was never indexed.
	LineIndex []inspection.LineIndexEntry `json:"line_index,omitempty"`
}

// LogDir is the directory holding cached job logs and records.
func (s *Store) LogDir(repo github.Repo, runID int64, attempt int) string {
	return filepath.Join(s.RunDir(repo, runID, attempt), "jobs")
}

// SaveLog stores a retrieved log and its record from an in-memory buffer.
//
// It exists for tests and small fixtures. Production retrieval must not use it:
// it needs the whole body in memory (up to MaxLogBytes), so retrieval streams
// the download straight to disk and then calls SaveLogRecord, which keeps peak
// memory constant regardless of log size.
func (s *Store) SaveLog(repo github.Repo, runID int64, attempt int, rec LogRecord, data []byte) error {
	if rec.JobID == 0 {
		return errors.New("cannot cache log for job without ID")
	}
	if err := fsutil.WriteFileAtomic(s.LogPath(repo, runID, attempt, rec.JobID), data); err != nil {
		return err
	}
	return s.SaveLogRecord(repo, runID, attempt, rec)
}

// SaveLogRecord writes only the log record. Retrieval streams the log file
// itself into place and then calls this.
func (s *Store) SaveLogRecord(repo github.Repo, runID int64, attempt int, rec LogRecord) error {
	if rec.JobID == 0 {
		return errors.New("cannot cache log for job without ID")
	}
	dir := s.LogDir(repo, runID, attempt)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(dir, fmt.Sprintf("%d.json", rec.JobID)), rec); err != nil {
		return err
	}
	s.invalidateIndex()
	return nil
}

// OpenLog opens a cached log for streaming. The caller must close it.
func (s *Store) OpenLog(repo github.Repo, runID int64, attempt int, jobID int64) (io.ReadCloser, error) {
	return os.Open(s.LogPath(repo, runID, attempt, jobID))
}

// LoadLogRecord reads only the cached log record, leaving the log body on
// disk. Cache hits do not need the content.
func (s *Store) LoadLogRecord(repo github.Repo, runID int64, attempt int, jobID int64) (LogRecord, bool, error) {
	var rec LogRecord
	ok, err := readJSON(filepath.Join(s.LogDir(repo, runID, attempt), fmt.Sprintf("%d.json", jobID)), &rec)
	if err != nil || !ok {
		return LogRecord{}, false, err
	}
	return rec, true, nil
}

// LoadLog returns a cached log and its record.
func (s *Store) LoadLog(repo github.Repo, runID int64, attempt int, jobID int64) ([]byte, LogRecord, bool, error) {
	dir := s.RunDir(repo, runID, attempt)
	var rec LogRecord
	ok, err := readJSON(filepath.Join(dir, "jobs", fmt.Sprintf("%d.json", jobID)), &rec)
	if err != nil || !ok {
		return nil, LogRecord{}, false, err
	}
	data, err := os.ReadFile(s.LogPath(repo, runID, attempt, jobID))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, LogRecord{}, false, nil
		}
		return nil, LogRecord{}, false, err
	}
	return data, rec, true, nil
}

// Clear removes every cached entry.
func (s *Store) Clear() error {
	root := s.Root
	if strings.TrimSpace(root) == "" {
		return errors.New("cache directory is empty")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	// Never delete a filesystem root or a directory containing the working dir.
	if err := fsutil.GuardReplaceable(abs); err != nil {
		return err
	}
	// trash/ and tmp/ hold only detached directories and abandoned staging
	// files, and Info counts them as part of the footprint. Removing them too is
	// what makes an explicit clear leave nothing the next `cache info` reports.
	var errs []error
	for _, sub := range []string{Version, "trash", "tmp"} {
		if err := os.RemoveAll(filepath.Join(abs, sub)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// PruneOptions bounds the cache. A zero field disables that bound; the orphan
// sweep always runs.
type PruneOptions struct {
	// MaxBytes is the total size the cache is reduced to, oldest first.
	MaxBytes int64
	// MaxAge removes runs whose newest byte is older than this.
	MaxAge time.Duration
}

// PruneResult reports what a prune pass removed.
type PruneResult struct {
	Runs        int
	Files       int
	Bytes       int64
	Orphans     int
	OrphanBytes int64
	Skipped     int
}

type runMeta struct {
	path  string
	size  int64
	files int
	at    time.Time
}

// Prune evicts runs by age and total size, oldest first, and removes log bodies
// left behind by a crash between the body write and its record. Eviction renames
// the run directory away before deleting it, so a concurrent reader's ENOENT
// surfaces as the ordinary cache-miss path instead of a half-deleted entry.
// indexName is the prune accelerator inside the version directory. It is a
// snapshot, not a source of truth: the filesystem remains authoritative and any
// disagreement simply falls back to a walk.
const indexName = "index.json"

// RunIndexEntry is one run directory as recorded by the cache index.
type RunIndexEntry struct {
	Path  string    `json:"path"`
	Size  int64     `json:"size"`
	Files int       `json:"files"`
	At    time.Time `json:"at"`
}

// cacheIndex is written after every prune. Sizes may be stale when a log was
// added later; that can only make eviction too conservative, never too
// aggressive, because a stale size is never larger than the real one.
//
// That holds for anything the cache itself writes. A file deleted from under the
// cache makes the recorded size larger than the real one, so a stale entry can
// also make total-size eviction slightly more eager — still bounded by one run's
// worth of over-count, and never able to evict a run that is not already the
// oldest candidate.
type cacheIndex struct {
	Version string          `json:"version"`
	BuiltAt time.Time       `json:"built_at"`
	Runs    []RunIndexEntry `json:"runs"`
}

func (s *Store) indexPath() string { return filepath.Join(s.Root, Version, indexName) }

// invalidateIndex drops the prune snapshot after a write changes what is on
// disk. The snapshot is validated by run-directory membership only, so adding
// logs to an existing run would otherwise leave Info and Prune using stale
// sizes. It is an accelerator, so a failed unlink is harmless: the walk remains
// authoritative and the next prune rewrites it.
func (s *Store) invalidateIndex() {
	_ = os.Remove(s.indexPath())
}

func (s *Store) loadIndex() (cacheIndex, bool) {
	var idx cacheIndex
	ok, err := readJSON(s.indexPath(), &idx)
	if err != nil || !ok || idx.Version != Version {
		return cacheIndex{}, false
	}
	return idx, true
}

func (s *Store) saveIndex(runs []runMeta) {
	idx := cacheIndex{Version: Version, BuiltAt: time.Now().UTC(), Runs: make([]RunIndexEntry, 0, len(runs))}
	for _, r := range runs {
		idx.Runs = append(idx.Runs, RunIndexEntry{Path: r.path, Size: r.size, Files: r.files, At: r.at})
	}
	// The index is only an accelerator: on failure the walk stays in charge.
	_ = writeJSON(s.indexPath(), idx)
}

func (s *Store) Prune(opt PruneOptions) (PruneResult, error) {
	var res PruneResult
	s.sweepTrash()
	s.sweepDownloadTemp()
	runsDir := filepath.Join(s.Root, Version)
	owners, err := os.ReadDir(runsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return res, nil
		}
		return res, err
	}

	runs, scan, err := s.scanRuns(runsDir, owners)
	if err != nil {
		return res, err
	}
	res.Orphans += scan.orphans
	res.OrphanBytes += scan.orphanBytes
	res.Skipped += scan.skipped

	// Oldest first: age eviction is exact, size eviction takes from the tail.
	slices.SortFunc(runs, func(a, b runMeta) int { return a.at.Compare(b.at) })
	var total int64
	for _, r := range runs {
		total += r.size
	}
	now := time.Now()
	kept := make([]runMeta, 0, len(runs))
	for _, r := range runs {
		// A run with no dated file (empty, or metadata lost) reports a zero
		// time. Treating that as "never old" would let such husks escape
		// --max-age forever; it is safe to evict them by age because they hold
		// nothing a newer run could still need.
		tooOld := opt.MaxAge > 0 && (r.at.IsZero() || now.Sub(r.at) > opt.MaxAge)
		tooBig := opt.MaxBytes > 0 && total > opt.MaxBytes
		if !tooOld && !tooBig {
			kept = append(kept, r)
			continue
		}
		if err := s.removeRunDir(r.path); err != nil {
			res.Skipped++
			kept = append(kept, r)
			continue
		}
		res.Runs++
		res.Files += r.files
		res.Bytes += r.size
		total -= r.size
	}
	s.saveIndex(kept)
	return res, nil
}

// pruneScan accumulates what the collection step found.
type pruneScan struct {
	orphans     int
	orphanBytes int64
	skipped     int
}

// scanRuns collects the run directories to consider. The index is used only when
// it accounts for every run directory on disk: a mismatch means the snapshot is
// stale, so the picture is rebuilt by walking instead. Stale sizes in a matching
// index can only under-evict, never over-evict.
func (s *Store) scanRuns(runsDir string, owners []os.DirEntry) ([]runMeta, pruneScan, error) {
	var scan pruneScan
	if idx, ok := s.loadIndex(); ok {
		if indexMatchesDisk(idx, runPathsOnDisk(runsDir, owners)) {
			runs := make([]runMeta, 0, len(idx.Runs))
			for _, e := range idx.Runs {
				if !fsutil.Exists(e.Path) {
					continue
				}
				// The index is user-writable; eviction already refuses paths
				// outside the cache, and the destructive orphan sweep must
				// honour the same boundary rather than trust the snapshot.
				if !fsutil.IsWithin(e.Path, runsDir) {
					scan.skipped++
					continue
				}
				orphans, orphanBytes, err := sweepOrphanBodies(e.Path)
				if err != nil {
					scan.skipped++
					continue
				}
				scan.orphans += orphans
				scan.orphanBytes += orphanBytes
				// The snapshot was written after that prune's own sweep, so it
				// does not contain the body just swept and must not have its
				// bytes taken off again; doing so under-reported the run, and
				// with it `cache info`. The index is user-writable, so a
				// negative entry is still clamped rather than trusted.
				meta := runMeta{path: e.Path, size: e.Size, files: e.Files, at: e.At}
				if meta.size < 0 {
					meta.size = 0
				}
				if meta.files < 0 {
					meta.files = 0
				}
				runs = append(runs, meta)
			}
			return runs, scan, nil
		}
	}
	runs, err := s.walkRuns(runsDir, owners, &scan)
	return runs, scan, err
}

// parallelFor calls fn for every index in [0, n) on at most
// parallel.Workers(0) goroutines and returns once all of them have finished.
// Indices are handed out from a shared counter, so a slow item does not stall
// the others. Each call must only write to the slot for its own index;
// wg.Wait establishes the happens-before edge for the caller's reads.
func parallelFor(n int, fn func(i int)) {
	workers := parallel.Workers(0)
	if workers > n {
		workers = n
	}
	if workers <= 1 {
		for i := 0; i < n; i++ {
			fn(i)
		}
		return
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				fn(i)
			}
		}()
	}
	wg.Wait()
}

// runDirs lists every run directory under runsDir, in the order a serial walk
// visits them. unreadable counts the owner and repo directories that could not
// be listed.
func runDirs(runsDir string, owners []os.DirEntry) (dirs []string, unreadable int) {
	for _, owner := range owners {
		if !owner.IsDir() {
			continue
		}
		ownerDir := filepath.Join(runsDir, owner.Name())
		repos, err := os.ReadDir(ownerDir)
		if err != nil {
			unreadable++
			continue
		}
		for _, repo := range repos {
			if !repo.IsDir() {
				continue
			}
			repoDir := filepath.Join(ownerDir, repo.Name())
			entries, err := os.ReadDir(repoDir)
			if err != nil {
				unreadable++
				continue
			}
			for _, entry := range entries {
				if !entry.IsDir() {
					continue
				}
				dirs = append(dirs, filepath.Join(repoDir, entry.Name()))
			}
		}
	}
	return dirs, unreadable
}

// walkRuns scans every run directory on disk. It is the authoritative path and
// the one that rebuilds the index after a mismatch.
//
// The run directories are visited concurrently: a shared cache holds thousands
// of them, and each one costs a directory walk plus a stat per file, so the
// serial version is latency-bound on the filesystem. Results are merged in
// directory order, so the run list, the orphan totals and the skipped count are
// exactly what the serial walk produced. Each worker only touches the run
// directory it was given, which is what makes the orphan sweep safe to run
// concurrently: deletions in one run directory cannot affect another.
func (s *Store) walkRuns(runsDir string, owners []os.DirEntry, scan *pruneScan) ([]runMeta, error) {
	dirs, unreadable := runDirs(runsDir, owners)
	scan.skipped += unreadable
	if len(dirs) == 0 {
		return nil, nil
	}
	type outcome struct {
		meta        runMeta
		orphans     int
		orphanBytes int64
		skipped     int
		ok          bool
	}
	out := make([]outcome, len(dirs))
	parallelFor(len(dirs), func(i int) {
		dir := dirs[i]
		orphans, orphanBytes, err := sweepOrphanBodies(dir)
		if err != nil {
			out[i].skipped = 1
			return
		}
		// Counted before the scan, exactly as the serial walk did: a run whose
		// scan fails still reports the orphans its sweep removed.
		out[i].orphans, out[i].orphanBytes = orphans, orphanBytes
		// scanRun measures the directory after the sweep, so its totals are
		// already the run without the swept bodies; those are reported through
		// scan.orphans and scan.orphanBytes. Taking them off a second time made
		// every pruned run, and the index written from it, smaller than disk.
		meta, err := scanRun(dir)
		if err != nil {
			out[i].skipped = 1
			return
		}
		out[i].meta, out[i].ok = meta, true
	})
	runs := make([]runMeta, 0, len(dirs))
	for _, o := range out {
		scan.orphans += o.orphans
		scan.orphanBytes += o.orphanBytes
		scan.skipped += o.skipped
		if o.ok {
			runs = append(runs, o.meta)
		}
	}
	return runs, nil
}

// runPathsOnDisk lists every run directory path using directory entries only
// (no file walk), which is what validates an index snapshot.
func runPathsOnDisk(runsDir string, owners []os.DirEntry) map[string]struct{} {
	paths := make(map[string]struct{})
	for _, owner := range owners {
		if !owner.IsDir() {
			continue
		}
		ownerDir := filepath.Join(runsDir, owner.Name())
		repos, err := os.ReadDir(ownerDir)
		if err != nil {
			continue
		}
		for _, repo := range repos {
			if !repo.IsDir() {
				continue
			}
			repoDir := filepath.Join(ownerDir, repo.Name())
			entries, err := os.ReadDir(repoDir)
			if err != nil {
				continue
			}
			for _, entry := range entries {
				if entry.IsDir() {
					paths[filepath.Join(repoDir, entry.Name())] = struct{}{}
				}
			}
		}
	}
	return paths
}

// indexMatchesDisk reports whether a snapshot describes exactly the run
// directories present on disk. Membership matters, not just cardinality: one run
// added and another removed leaves the count unchanged, and a count-only check
// would then reuse a snapshot that has never heard of the new run.
func indexMatchesDisk(idx cacheIndex, onDisk map[string]struct{}) bool {
	if len(idx.Runs) != len(onDisk) {
		return false
	}
	for _, entry := range idx.Runs {
		if _, ok := onDisk[entry.Path]; !ok {
			return false
		}
	}
	return true
}

// sweepOrphanBodies removes log bodies with no record beside them. A record
// without a body is a documented, meaningful state (the log was never
// retrieved), so it is left alone.
func sweepOrphanBodies(runDir string) (files int, bytes int64, err error) {
	jobsDir := filepath.Join(runDir, "jobs")
	entries, err := os.ReadDir(jobsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() {
			continue
		}
		if strings.HasPrefix(name, ".log-") {
			// Retrieval streams each log into a staging file inside jobs/ and
			// renames it into place, so a killed process leaves one behind. The
			// mtime check keeps a live download safe: a file still being written
			// has a fresh timestamp, the same protection tmp/ staging gets.
			info, infoErr := entry.Info()
			if infoErr != nil || time.Since(info.ModTime()) < downloadTempRetention {
				continue
			}
			if os.Remove(filepath.Join(jobsDir, name)) != nil {
				continue
			}
			files++
			bytes += info.Size()
			continue
		}
		if !strings.HasSuffix(name, ".log") {
			continue
		}
		record := strings.TrimSuffix(name, ".log") + ".json"
		if fsutil.Exists(filepath.Join(jobsDir, record)) {
			continue
		}
		// Retrieval renames the body into place and only then writes the
		// record, so a body with no record can be a live download caught
		// between the two steps. The same fresh-mtime guard the .log- staging
		// sweep uses keeps that body safe; a settled orphan is older than the
		// retention window and is still reaped.
		info, infoErr := entry.Info()
		if infoErr != nil || time.Since(info.ModTime()) < downloadTempRetention {
			continue
		}
		var size int64
		if infoErr == nil {
			size = info.Size()
		}
		if rmErr := os.Remove(filepath.Join(jobsDir, name)); rmErr != nil {
			continue
		}
		files++
		bytes += size
	}
	return files, bytes, nil
}

// scanRun measures one run directory and dates it by its cached metadata, or by
// its newest file when the metadata is missing or unreadable.
func scanRun(runDir string) (runMeta, error) {
	meta := runMeta{path: runDir}
	err := filepath.WalkDir(runDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		// Only regular files count, which is what fsutil.DirSize reports: the
		// snapshot feeds Info, and both paths must describe one cache the same way.
		if !d.Type().IsRegular() {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}
		meta.files++
		meta.size += info.Size()
		if info.ModTime().After(meta.at) {
			meta.at = info.ModTime()
		}
		return nil
	})
	if err != nil {
		return meta, err
	}
	// A run directory with no files (metadata lost, or a run whose writes never
	// completed) has no dated file to fall back on. Its own mtime is the only
	// honest age available, and it keeps a directory created moments ago from
	// being classified as the oldest thing in the cache.
	if meta.at.IsZero() {
		if info, statErr := os.Stat(runDir); statErr == nil {
			meta.at = info.ModTime()
		}
	}
	// CachedAt dates the metadata, but retrieval writes logs after the metadata
	// was cached, so it can be older than the newest byte on disk. Taking the
	// later of the two keeps age eviction honest: a run retrieved today must not
	// look as old as its metadata, and a run whose files were refreshed later is
	// dated by those files.
	var entry RunEntry
	if ok, readErr := readJSON(filepath.Join(runDir, "run.json"), &entry); readErr == nil && ok &&
		entry.CachedAt.After(meta.at) {
		meta.at = entry.CachedAt
	}
	return meta, nil
}

// trashRetention is how long a detached run directory may sit in trash/ before
// the next prune sweeps it. removeRunDir renames before deleting so a concurrent
// reader never sees a half-removed tree; when the delete itself then fails (a
// locked file on Windows, a full disk), the bytes must not stay forever while
// the cache reports them as reclaimed.
const trashRetention = time.Hour

// trashDetachedAt recovers when a trash entry was detached. removeRunDir stamps
// the destination name with UnixNano for exactly this reason: a rename preserves
// the moved directory's own mtime, which records when the run was last written
// rather than when it was detached. Using the mtime would sweep an old run the
// instant its delete failed, while a recently written run would keep its bytes
// for an hour after the detachment that was supposed to be retried.
func trashDetachedAt(name string) (time.Time, bool) {
	i := strings.IndexByte(name, '-')
	if i <= 0 {
		return time.Time{}, false
	}
	nanos, err := strconv.ParseInt(name[:i], 10, 64)
	if err != nil || nanos <= 0 {
		return time.Time{}, false
	}
	return time.Unix(0, nanos), true
}

// sweepTrash deletes detached run directories older than trashRetention. It is
// best effort: an empty or unreadable trash directory is not an error, and a
// failure to remove one entry just leaves it for the next pass.
func (s *Store) sweepTrash() {
	trashRoot := filepath.Join(s.Root, "trash")
	holders, err := os.ReadDir(trashRoot)
	if err != nil {
		return
	}
	for _, holder := range holders {
		if !holder.IsDir() {
			continue
		}
		holderDir := filepath.Join(trashRoot, holder.Name())
		entries, err := os.ReadDir(holderDir)
		if err != nil {
			continue
		}
		empty := true
		for _, entry := range entries {
			detachedAt, ok := trashDetachedAt(entry.Name())
			if !ok {
				info, infoErr := entry.Info()
				if infoErr != nil {
					empty = false
					continue
				}
				detachedAt = info.ModTime()
			}
			if time.Since(detachedAt) < trashRetention {
				empty = false
				continue
			}
			if os.RemoveAll(filepath.Join(holderDir, entry.Name())) != nil {
				empty = false
			}
		}
		// Drop the per-process holder once it holds nothing, so cleared caches do
		// not accumulate empty directories.
		if empty {
			os.Remove(holderDir)
		}
	}
}

// downloadTempRetention is how long an abandoned download staging file may sit
// in tmp/ before the next prune sweeps it. It is far longer than
// trashRetention on purpose: a single log may legitimately take a while on a
// slow connection, and deleting a file that is still being written would make
// the download's final rename fail with ENOENT. A day matches the staging sweep
// in report export.
const downloadTempRetention = 24 * time.Hour

// sweepDownloadTemp removes abandoned download staging files. Retrieval creates
// its temporary file under <root>/tmp and removes it on every error path, but a
// killed process leaves one behind, and nothing else ever looks at that
// directory: without a sweep the bytes stay forever and never appear in Info.
func (s *Store) sweepDownloadTemp() {
	tmpDir := filepath.Join(s.Root, "tmp")
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-downloadTempRetention)
	for _, entry := range entries {
		// A directory here is not a download staging file; leave it alone.
		if entry.IsDir() {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil || info.ModTime().After(cutoff) {
			continue
		}
		os.Remove(filepath.Join(tmpDir, entry.Name()))
	}
}

// removeRunDir detaches a run directory with a rename before deleting it, so a
// concurrent process sees a plain missing entry rather than a partial tree.
func (s *Store) removeRunDir(dir string) error {
	runsDir := filepath.Join(s.Root, Version)
	if !fsutil.IsWithin(dir, runsDir) {
		return fmt.Errorf("refusing to prune %s: outside the cache", dir)
	}
	trash := filepath.Join(s.Root, "trash", fmt.Sprintf("%d", os.Getpid()))
	if err := os.MkdirAll(trash, 0o700); err != nil {
		return err
	}
	dst := filepath.Join(trash, fmt.Sprintf("%d-%s", time.Now().UnixNano(), filepath.Base(dir)))
	if err := os.Rename(dir, dst); err != nil {
		// Another process may be pruning the same entry; a direct remove is the
		// only way to make progress, and a lost race is harmless.
		return os.RemoveAll(dir)
	}
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	return nil
}

// Info summarizes the cache.
type Info struct {
	Root  string
	Runs  int
	Files int
	Bytes int64
	// Errors counts entries that could not be read. A single unreadable file or
	// one deleted by a concurrent `cache clear` must not abort the summary.
	Errors int
}

// Info walks the cache and reports its size.
func (s *Store) Info() (Info, error) {
	info := Info{Root: s.Root}
	// Detached run directories and abandoned download staging files are part of
	// the footprint: a prune that failed to delete one must not make the cache
	// look smaller than the disk says it is. Counted first so an otherwise empty
	// cache still reports them.
	for _, sub := range []string{"trash", "tmp"} {
		files, bytes, err := fsutil.DirSize(filepath.Join(s.Root, sub))
		if err != nil {
			info.Errors++
		}
		info.Files += files
		info.Bytes += bytes
	}
	runsDir := filepath.Join(s.Root, Version)
	owners, err := os.ReadDir(runsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return info, nil
		}
		return info, err
	}
	// A snapshot that covers exactly the run directories on disk turns the
	// summary into one file read instead of a full walk of every cached log. The
	// membership check keeps this from reporting a cache it has never seen.
	if idx, ok := s.loadIndex(); ok && indexMatchesDisk(idx, runPathsOnDisk(runsDir, owners)) {
		info.Runs = len(idx.Runs)
		for _, entry := range idx.Runs {
			info.Files += entry.Files
			info.Bytes += entry.Size
		}
		return info, nil
	}
	// The same concurrent walk Prune uses: the run directories are sized in
	// parallel and the totals merged in directory order, so Files, Bytes and
	// Errors are what the serial walk reported.
	dirs, _ := runDirs(runsDir, owners)
	type size struct {
		files int
		bytes int64
		err   bool
	}
	sizes := make([]size, len(dirs))
	parallelFor(len(dirs), func(i int) {
		files, bytes, err := fsutil.DirSize(dirs[i])
		sizes[i] = size{files: files, bytes: bytes, err: err != nil}
	})
	info.Runs = len(dirs)
	for _, sz := range sizes {
		if sz.err {
			info.Errors++
			continue
		}
		info.Files += sz.files
		info.Bytes += sz.bytes
	}
	return info, nil
}
