// Package cache stores run metadata and retrieved logs locally.
package cache

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/0xA672/rnv/internal/fsutil"
	"github.com/0xA672/rnv/internal/github"
)

// Version is part of the on-disk layout. Bumping it invalidates old entries.
// v2: path components are case-folded and charset-filtered.
const Version = "v2"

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
		return "_"
	}
	if isWindowsReservedName(s) {
		return "_" + s
	}
	return s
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
	Run      github.Run `json:"run"`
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
	if err := checkCacheable(run); err != nil {
		return err
	}
	return writeJSON(s.runFile(repo, run.ID, run.Attempt, "run.json"),
		RunEntry{CachedAt: time.Now().UTC(), Run: run})
}

// LoadRun reads cached run metadata.
func (s *Store) LoadRun(repo github.Repo, runID int64, attempt int) (github.Run, bool, error) {
	var entry RunEntry
	ok, err := readJSON(s.runFile(repo, runID, attempt, "run.json"), &entry)
	if err != nil || !ok {
		return github.Run{}, false, err
	}
	return entry.Run, true, nil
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
	var entry JobsEntry
	ok, err := readJSON(s.runFile(repo, runID, attempt, "jobs.json"), &entry)
	if err != nil || !ok {
		return nil, false, err
	}
	return entry.Jobs, true, nil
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

// SaveLog stores a retrieved log and its record.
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

// Info summarizes the cache.
type Info struct {
	Root  string
	Runs  int
	Files int
	Bytes int64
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
					return info, err
				}
				info.Files += files
				info.Bytes += bytes
			}
		}
	}
	return info, nil
}
