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
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/0xA672/rnv/internal/fsutil"
	"github.com/0xA672/rnv/internal/github"
)

// Version is part of the on-disk layout. Bumping it invalidates old entries.
// v2: path components are case-folded and charset-filtered.
// v3: components keep unicode letters/digits and gain a digest suffix when the
// sanitized form is lossy or longer than maxComponentBytes.
const Version = "v3"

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

func sanitize(part string) string {
	var b strings.Builder
	for _, r := range part {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.':
			b.WriteRune(r)
		case unicode.IsLetter(r), unicode.IsDigit(r):
			// Preserve letters and digits outside ASCII: replacing them would
			// merge distinct repository names into one path component.
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	// Windows silently drops trailing dots, so "repo." and "repo" would
	// otherwise alias one directory. Case folding makes a user-supplied --repo
	// hit the entry the API canonicalised (macOS and Windows default
	// filesystems are case-insensitive anyway).
	s := strings.ToLower(strings.TrimRight(b.String(), "."))
	if strings.Trim(s, ".") == "" {
		// "", ".", ".." and friends name nothing and could traverse.
		return "_" + shortHash(part)
	}
	if isWindowsReservedName(s) {
		s = "_" + s
	}
	// The component is either lossy (the sanitized form differs from a plain
	// lowercased input, so two distinct names could map to it) or too long to
	// be a safe path element. Binding it to the original's digest keeps the
	// mapping injective and every component within filesystem limits.
	if s != strings.ToLower(part) || len(s) > maxComponentBytes {
		return shortenWithHash(s, shortHash(part))
	}
	return s
}

const (
	// maxComponentBytes keeps a single path component well under NAME_MAX (255)
	// and leaves room for the hash suffix and the cache path above it.
	maxComponentBytes = 64
	hashHexLen        = 8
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

// isWindowsReservedName reports whether s names a reserved Windows device. The
// reserves apply with an extension too: NUL.txt is still NUL.
func isWindowsReservedName(s string) bool {
	base := s
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	switch base {
	case "con", "prn", "aux", "nul":
		return true
	}
	if len(base) == 4 {
		prefix := base[:3]
		if (prefix == "com" || prefix == "lpt") && base[3] >= '1' && base[3] <= '9' {
			return true
		}
	}
	return false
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
	return writeJSON(s.runFile(repo, run.ID, run.Attempt, "run.json"),
		RunEntry{CachedAt: time.Now().UTC(), ETag: etag, Run: run})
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
	return writeJSON(s.runFile(repo, run.ID, attempt, "jobs.json"),
		JobsEntry{CachedAt: time.Now().UTC(), Jobs: jobs})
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
	return writeJSON(filepath.Join(dir, fmt.Sprintf("%d.json", rec.JobID)), rec)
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
	versionDir := filepath.Join(abs, Version)
	if !fsutil.Exists(versionDir) {
		return nil
	}
	return os.RemoveAll(versionDir)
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
type cacheIndex struct {
	Version string          `json:"version"`
	BuiltAt time.Time       `json:"built_at"`
	Runs    []RunIndexEntry `json:"runs"`
}

func (s *Store) indexPath() string { return filepath.Join(s.Root, Version, indexName) }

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
	sort.Slice(runs, func(i, j int) bool { return runs[i].at.Before(runs[j].at) })
	var total int64
	for _, r := range runs {
		total += r.size
	}
	now := time.Now()
	kept := make([]runMeta, 0, len(runs))
	for _, r := range runs {
		tooOld := opt.MaxAge > 0 && !r.at.IsZero() && now.Sub(r.at) > opt.MaxAge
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
// it accounts for every run directory on disk: a count mismatch means a run was
// added since the snapshot, so the picture is rebuilt by walking instead. Stale
// sizes in a matching index can only under-evict, never over-evict.
func (s *Store) scanRuns(runsDir string, owners []os.DirEntry) ([]runMeta, pruneScan, error) {
	var scan pruneScan
	if idx, ok := s.loadIndex(); ok {
		if onDisk := countRunDirs(runsDir, owners); onDisk == len(idx.Runs) {
			runs := make([]runMeta, 0, len(idx.Runs))
			for _, e := range idx.Runs {
				if !fsutil.Exists(e.Path) {
					continue
				}
				orphans, orphanBytes, err := sweepOrphanBodies(e.Path)
				if err != nil {
					scan.skipped++
					continue
				}
				scan.orphans += orphans
				scan.orphanBytes += orphanBytes
				meta := runMeta{path: e.Path, size: e.Size - orphanBytes, files: e.Files - orphans, at: e.At}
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

// walkRuns scans every run directory on disk. It is the authoritative path and
// the one that rebuilds the index after a mismatch.
func (s *Store) walkRuns(runsDir string, owners []os.DirEntry, scan *pruneScan) ([]runMeta, error) {
	var runs []runMeta
	for _, owner := range owners {
		if !owner.IsDir() {
			continue
		}
		ownerDir := filepath.Join(runsDir, owner.Name())
		repos, err := os.ReadDir(ownerDir)
		if err != nil {
			scan.skipped++
			continue
		}
		for _, repo := range repos {
			if !repo.IsDir() {
				continue
			}
			repoDir := filepath.Join(ownerDir, repo.Name())
			entries, err := os.ReadDir(repoDir)
			if err != nil {
				scan.skipped++
				continue
			}
			for _, entry := range entries {
				if !entry.IsDir() {
					continue
				}
				dir := filepath.Join(repoDir, entry.Name())
				orphans, orphanBytes, err := sweepOrphanBodies(dir)
				if err != nil {
					scan.skipped++
					continue
				}
				scan.orphans += orphans
				scan.orphanBytes += orphanBytes
				meta, err := scanRun(dir)
				if err != nil {
					scan.skipped++
					continue
				}
				meta.size -= orphanBytes
				if meta.size < 0 {
					meta.size = 0
				}
				meta.files -= orphans
				if meta.files < 0 {
					meta.files = 0
				}
				runs = append(runs, meta)
			}
		}
	}
	return runs, nil
}

// countRunDirs counts run directories cheaply (directory entries only, no file
// walk), which is what validates an index snapshot.
func countRunDirs(runsDir string, owners []os.DirEntry) int {
	n := 0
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
			entries, err := os.ReadDir(filepath.Join(ownerDir, repo.Name()))
			if err != nil {
				continue
			}
			for _, entry := range entries {
				if entry.IsDir() {
					n++
				}
			}
		}
	}
	return n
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
		if entry.IsDir() || !strings.HasSuffix(name, ".log") {
			continue
		}
		record := strings.TrimSuffix(name, ".log") + ".json"
		if fsutil.Exists(filepath.Join(jobsDir, record)) {
			continue
		}
		var size int64
		if info, infoErr := entry.Info(); infoErr == nil {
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
	var entry RunEntry
	if ok, readErr := readJSON(filepath.Join(runDir, "run.json"), &entry); readErr == nil && ok && !entry.CachedAt.IsZero() {
		meta.at = entry.CachedAt
	}
	return meta, nil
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
	runsDir := filepath.Join(s.Root, Version)
	owners, err := os.ReadDir(runsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return info, nil
		}
		return info, err
	}
	for _, owner := range owners {
		if !owner.IsDir() {
			continue
		}
		repos, err := os.ReadDir(filepath.Join(runsDir, owner.Name()))
		if err != nil {
			continue
		}
		for _, repo := range repos {
			if !repo.IsDir() {
				continue
			}
			repoDir := filepath.Join(runsDir, owner.Name(), repo.Name())
			runs, err := os.ReadDir(repoDir)
			if err != nil {
				continue
			}
			for _, run := range runs {
				if !run.IsDir() {
					continue
				}
				info.Runs++
				files, bytes, err := fsutil.DirSize(filepath.Join(repoDir, run.Name()))
				if err != nil {
					info.Errors++
					continue
				}
				info.Files += files
				info.Bytes += bytes
			}
		}
	}
	return info, nil
}
