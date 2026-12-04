package cache

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/0xA672/rnv/internal/fsutil"
	"github.com/0xA672/rnv/internal/github"
)

func testRepo() github.Repo { return github.Repo{Owner: "owner", Name: "repo"} }

func TestRunRoundTripPerAttempt(t *testing.T) {
	store := New(t.TempDir())
	repo := testRepo()

	first := github.Run{ID: 42, Attempt: 1, Status: "completed", Conclusion: "failure", HeadSHA: "aaa"}
	second := github.Run{ID: 42, Attempt: 2, Status: "completed", Conclusion: "success", HeadSHA: "bbb"}
	if err := store.SaveRun(repo, first); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveRun(repo, second); err != nil {
		t.Fatal(err)
	}

	got, ok, err := store.LoadRun(repo, 42, 1)
	if err != nil || !ok || got.Conclusion != "failure" {
		t.Fatalf("attempt 1: %#v ok=%v err=%v", got, ok, err)
	}
	got, ok, err = store.LoadRun(repo, 42, 2)
	if err != nil || !ok || got.Conclusion != "success" {
		t.Fatalf("attempt 2: %#v ok=%v err=%v", got, ok, err)
	}
	if _, ok, _ := store.LoadRun(repo, 43, 1); ok {
		t.Fatal("unexpected cache hit for another run")
	}
}

func TestJobsAndLogRoundTrip(t *testing.T) {
	store := New(t.TempDir())
	repo := testRepo()
	run := github.Run{ID: 42, Attempt: 1, Status: "completed"}
	jobs := []github.Job{{ID: 7, Name: "test-linux", Conclusion: "success"}}
	if err := store.SaveJobs(repo, run, jobs); err != nil {
		t.Fatal(err)
	}
	got, ok, err := store.LoadJobs(repo, 42, 1)
	if err != nil || !ok || len(got) != 1 || got[0].Name != "test-linux" {
		t.Fatalf("%#v ok=%v err=%v", got, ok, err)
	}

	rec := LogRecord{JobID: 7, JobName: "test-linux", State: "complete", Bytes: 5, Lines: 2, RetrievedAt: time.Now().UTC()}
	if err := store.SaveLog(repo, 42, 1, rec, []byte("a\nb\n")); err != nil {
		t.Fatal(err)
	}
	data, gotRec, ok, err := store.LoadLog(repo, 42, 1, 7)
	if err != nil || !ok || string(data) != "a\nb\n" || gotRec.State != "complete" {
		t.Fatalf("log: %q %#v ok=%v err=%v", data, gotRec, ok, err)
	}
	if _, _, ok, _ := store.LoadLog(repo, 42, 2, 7); ok {
		t.Fatal("log must not leak across attempts")
	}
}

func TestLoadRejectsCorruptJSON(t *testing.T) {
	store := New(t.TempDir())
	repo := testRepo()
	dir := store.RunDir(repo, 42, 1)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.LoadRun(repo, 42, 1); err == nil {
		t.Fatal("expected an error for corrupt cache")
	}
}

func TestClearRemovesOnlyCacheVersion(t *testing.T) {
	root := t.TempDir()
	store := New(root)
	repo := testRepo()
	if err := store.SaveJobs(repo, github.Run{ID: 1, Attempt: 1, Status: "completed"}, []github.Job{{ID: 1}}); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(root, "unrelated.txt")
	if err := os.WriteFile(keep, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Clear(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, Version)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cache not removed: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("unrelated file removed: %v", err)
	}
	// Clearing an empty cache is a no-op.
	if err := store.Clear(); err != nil {
		t.Fatalf("second clear: %v", err)
	}
}

func TestClearRefusesDangerousRoots(t *testing.T) {
	if err := New("/").Clear(); err == nil {
		t.Fatal("expected refusal for filesystem root")
	}
}

func TestInfo(t *testing.T) {
	store := New(t.TempDir())
	repo := testRepo()
	if err := store.SaveRun(repo, github.Run{ID: 1, Attempt: 1, Status: "completed"}); err != nil {
		t.Fatal(err)
	}
	info, err := store.Info()
	if err != nil {
		t.Fatal(err)
	}
	if info.Runs != 1 || info.Files == 0 || info.Bytes == 0 {
		t.Fatalf("info = %#v", info)
	}
}

func TestDefaultDirOverride(t *testing.T) {
	got, err := DefaultDir("/custom/cache")
	if err != nil || got != "/custom/cache" {
		t.Fatalf("got %q err %v", got, err)
	}
	t.Setenv("RNV_CACHE_DIR", "/env/cache")
	got, err = DefaultDir("")
	if err != nil || got != "/env/cache" {
		t.Fatalf("env: got %q err %v", got, err)
	}
}

func TestSanitizeSegments(t *testing.T) {
	store := New("/root")
	dir := store.RunDir(github.Repo{Owner: "../../etc", Name: ".."}, 1, 1)
	rel, err := filepath.Rel(filepath.Join("/root", Version), dir)
	if err != nil {
		t.Fatalf("rel: %v", err)
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "." || part == ".." {
			t.Fatalf("unsafe segment %q in %s", part, rel)
		}
		if len(part) > maxComponentBytes {
			t.Fatalf("segment %q is %d bytes, over the %d limit", part, len(part), maxComponentBytes)
		}
	}
}

func TestSanitizeHardening(t *testing.T) {
	// Inputs that are already canonical keep their plain form.
	unchanged := map[string]string{
		"com0":  "com0", // only COM1-COM9 are reserved
		"a-b_c": "a-b_c",
		"owner": "owner",
	}
	for in, want := range unchanged {
		if got := sanitize(in); got != want {
			t.Fatalf("sanitize(%q) = %q, want %q", in, got, want)
		}
	}

	// A non-canonical transform must stay injective: no two distinct inputs may
	// map to one component, or the cache would serve one repo's data for
	// another's.
	lossy := []string{
		"NUL", "NUL.txt", "con", "Com1", "lpt9", "repo.", "C:\\tmp", "a b",
		"..", "", "my repo", "my_repo", "my.repo", "仓库", "仓库/",
	}
	seen := make(map[string]string, len(lossy))
	for _, in := range lossy {
		got := sanitize(in)
		if prev, ok := seen[got]; ok {
			t.Fatalf("sanitize(%q) and sanitize(%q) both = %q", prev, in, got)
		}
		seen[got] = in
		if len(got) > maxComponentBytes {
			t.Fatalf("sanitize(%q) is %d bytes, over the %d limit", in, len(got), maxComponentBytes)
		}
	}
	if got := sanitize("NUL"); !strings.HasPrefix(got, "_nul-") {
		t.Fatalf("sanitize(NUL) = %q, want the reserved prefix plus a digest", got)
	}
	if got := sanitize("my repo"); got == "my_repo" {
		t.Fatalf("a lossy name aliased a literal one: %q", got)
	}
	// Non-ASCII names are not canonical, so they carry a digest suffix; the
	// readable prefix is still the lowercased name.
	if got := sanitize("仓库"); got == "仓库" || !strings.HasPrefix(got, "仓库-") {
		t.Fatalf("sanitize(仓库) = %q, want the name plus a digest suffix", got)
	}
	if got := sanitize("Ünïcode"); got == "ünïcode" || !strings.HasPrefix(got, "ünïcode-") {
		t.Fatalf("sanitize(Ünïcode) = %q, want the lowercased name plus a digest suffix", got)
	}

	long := strings.Repeat("a", 300)
	got := sanitize(long)
	if len(got) > maxComponentBytes {
		t.Fatalf("long name = %d bytes, over the %d limit", len(got), maxComponentBytes)
	}
	if again := sanitize(long); again != got {
		t.Fatalf("sanitize is not deterministic: %q vs %q", got, again)
	}
}

// Case folding is not injective (İ folds to i, the Kelvin sign to k), so a
// mapping that lowercases and compares would let two distinct names share a
// directory. Only an already-canonical name maps to itself; every other name
// is bound to its digest, so these pairs must all stay apart.
func TestSanitizeCollisionTable(t *testing.T) {
	pairs := [][2]string{
		{"i", "\u0130"}, // İ (U+0130) lowercases to i
		{"k", "\u212a"}, // Kelvin sign (U+212A) lowercases to k
		{"myrepo", "MyRepo"},
		{"owner", "Owner"},
		{"repo", "Repo"},
		{"a-b", "A-B"},
	}
	for _, p := range pairs {
		if sanitize(p[0]) == sanitize(p[1]) {
			t.Fatalf("sanitize(%q) and sanitize(%q) both = %q", p[0], p[1], sanitize(p[0]))
		}
	}
	// The canonical member of each pair keeps its plain form.
	for _, name := range []string{"i", "k", "myrepo", "owner", "repo", "a-b"} {
		if got := sanitize(name); got != name {
			t.Fatalf("sanitize(%q) = %q, want the canonical name unchanged", name, got)
		}
	}
}

// Only a canonical (already lower-case) name maps to itself. A mixed-case name
// is bound to its digest instead, so it can never alias the canonical entry:
// case folding is not injective, and aliasing two distinct names into one
// directory would serve one repository's runs and logs for another's. The cost
// is a cache miss (one re-download) when --repo is spelled with different case
// than the API canonicalised, never wrong data.
func TestRunDirIsInjectiveAcrossCase(t *testing.T) {
	store := New("/root")
	lower := store.RunDir(github.Repo{Owner: "owner", Name: "repo"}, 1, 1)
	mixed := store.RunDir(github.Repo{Owner: "Owner", Name: "Repo"}, 1, 1)
	if lower == mixed {
		t.Fatalf("case variants aliased one directory:\n%s\n%s", lower, mixed)
	}
	// The canonical spelling is stable and deterministic.
	again := store.RunDir(github.Repo{Owner: "owner", Name: "repo"}, 1, 1)
	if lower != again {
		t.Fatalf("canonical dir is not deterministic:\n%s\n%s", lower, again)
	}
}

func TestLoadLogRecordWithoutBody(t *testing.T) {
	store := New(t.TempDir())
	repo := testRepo()
	rec := LogRecord{JobID: 5, JobName: "x", State: "complete", Bytes: 4, Lines: 1}
	if err := store.SaveLog(repo, 42, 1, rec, []byte("log\n")); err != nil {
		t.Fatal(err)
	}
	got, ok, err := store.LoadLogRecord(repo, 42, 1, 5)
	if err != nil || !ok || got.State != "complete" || got.Bytes != 4 {
		t.Fatalf("record = %#v ok=%v err=%v", got, ok, err)
	}
	// The record stays readable when the body is gone; retrieval checks the
	// file separately before treating it as a cache hit.
	if err := os.Remove(store.LogPath(repo, 42, 1, 5)); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.LoadLogRecord(repo, 42, 1, 5); err != nil || !ok {
		t.Fatalf("record must be readable without the body: ok=%v err=%v", ok, err)
	}
}

// The store owns the completed-only rule, not its callers: an in-progress
// entry has no expiry, so caching one would make a stale cache hit permanent.
func TestCacheRejectsIncompleteRuns(t *testing.T) {
	store := New(t.TempDir())
	repo := testRepo()
	running := github.Run{ID: 7, Attempt: 1, Status: "in_progress"}
	queued := github.Run{ID: 8, Attempt: 1, Status: "queued"}

	if err := store.SaveRun(repo, running); !errors.Is(err, ErrRunNotComplete) {
		t.Fatalf("SaveRun(in_progress) = %v, want ErrRunNotComplete", err)
	}
	if err := store.SaveRun(repo, queued); !errors.Is(err, ErrRunNotComplete) {
		t.Fatalf("SaveRun(queued) = %v, want ErrRunNotComplete", err)
	}
	if err := store.SaveJobs(repo, running, []github.Job{{ID: 1}}); !errors.Is(err, ErrRunNotComplete) {
		t.Fatalf("SaveJobs(in_progress) = %v, want ErrRunNotComplete", err)
	}
	if err := store.SaveRun(repo, github.Run{Attempt: 1, Status: "completed"}); err == nil {
		t.Fatal("SaveRun without an ID must fail")
	}

	if _, ok, _ := store.LoadJobs(repo, 7, 1); ok {
		t.Fatal("job metadata for an incomplete run was cached")
	}
	if _, ok, _ := store.LoadRun(repo, 7, 1); ok {
		t.Fatal("run metadata for an incomplete run was cached")
	}
}

// seedRun creates one completed run directory with a log and its record.
func seedRun(t *testing.T, store *Store, repo github.Repo, runID int64, at time.Time, logBytes int) string {
	t.Helper()
	dir := store.RunDir(repo, runID, 1)
	jobsDir := filepath.Join(dir, "jobs")
	if err := os.MkdirAll(jobsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	run := github.Run{ID: runID, Attempt: 1, Status: "completed", Conclusion: "failure"}
	if err := writeJSON(filepath.Join(dir, "run.json"), RunEntry{CachedAt: at, Run: run}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobsDir, "1.log"), bytes.Repeat([]byte("a"), logBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(filepath.Join(jobsDir, "1.json"), LogRecord{JobID: 1, RetrievedAt: at}); err != nil {
		t.Fatal(err)
	}
	// Age is taken from the newest file as well as the cached metadata, and
	// run.json is itself one of those files, so the seed must be internally
	// consistent: a run seeded as old has old bytes everywhere.
	for _, path := range []string{
		filepath.Join(dir, "run.json"),
		filepath.Join(jobsDir, "1.log"),
		filepath.Join(jobsDir, "1.json"),
	} {
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestPruneRemovesRunsOlderThanMaxAge(t *testing.T) {
	store := New(t.TempDir())
	repo := testRepo()
	old := seedRun(t, store, repo, 1, time.Now().Add(-48*time.Hour), 64)
	fresh := seedRun(t, store, repo, 2, time.Now(), 64)

	res, err := store.Prune(PruneOptions{MaxAge: 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if res.Runs != 1 {
		t.Fatalf("removed %d runs, want 1", res.Runs)
	}
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old run survived the age bound: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh run was removed: %v", err)
	}
}

// Retrieval writes logs after the run metadata was cached, so a run fetched
// today must be dated by those bytes even though its metadata is old. Ageing by
// CachedAt alone would evict freshly retrieved output.
func TestPruneAgeUsesNewestLogBytes(t *testing.T) {
	store := New(t.TempDir())
	repo := testRepo()
	dir := seedRun(t, store, repo, 1, time.Now().Add(-48*time.Hour), 64)
	// A retrieval after the metadata was cached: the body is new, run.json is not.
	now := time.Now()
	if err := os.Chtimes(filepath.Join(dir, "jobs", "1.log"), now, now); err != nil {
		t.Fatal(err)
	}

	res, err := store.Prune(PruneOptions{MaxAge: 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if res.Runs != 0 {
		t.Fatalf("removed %d runs, want 0: the newest log is fresh", res.Runs)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("run with fresh log bytes was removed: %v", err)
	}
}

// A killed retrieval leaves its staging file inside jobs/, not tmp/, so the
// orphan sweep must reclaim it — while a file still being written (fresh mtime)
// stays put.
func TestPruneSweepsStaleStagingFilesInJobs(t *testing.T) {
	store := New(t.TempDir())
	repo := testRepo()
	dir := seedRun(t, store, repo, 1, time.Now(), 64)
	jobsDir := filepath.Join(dir, "jobs")
	stale := filepath.Join(jobsDir, ".log-stale")
	fresh := filepath.Join(jobsDir, ".log-fresh")
	for _, path := range []string{stale, fresh} {
		if err := os.WriteFile(path, []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-downloadTempRetention - time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}

	res, err := store.Prune(PruneOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Orphans != 1 {
		t.Fatalf("swept %d orphans, want 1", res.Orphans)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale staging file survived: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("a live staging file was removed: %v", err)
	}
}

// Adding a log to an existing run leaves the index's run-directory membership
// unchanged, so a snapshot that survives the write would make Info under-report
// and Prune under-evict. Writes must invalidate it.
func TestLogWriteInvalidatesIndex(t *testing.T) {
	store := New(t.TempDir())
	repo := testRepo()
	seedRun(t, store, repo, 1, time.Now(), 64)
	if _, err := store.Prune(PruneOptions{}); err != nil {
		t.Fatal(err)
	}
	if !fsutil.Exists(filepath.Join(store.Root, Version, indexName)) {
		t.Fatal("prune did not write an index")
	}
	before, err := store.Info()
	if err != nil {
		t.Fatal(err)
	}

	jobID := int64(2)
	if err := os.WriteFile(store.LogPath(repo, 1, 1, jobID), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveLogRecord(repo, 1, 1, LogRecord{JobID: jobID, RetrievedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	after, err := store.Info()
	if err != nil {
		t.Fatal(err)
	}
	if after.Files <= before.Files || after.Bytes <= before.Bytes {
		t.Fatalf("Info did not see the new log: before %+v, after %+v", before, after)
	}
}

func TestPruneEvictsOldestToReachMaxBytes(t *testing.T) {
	store := New(t.TempDir())
	repo := testRepo()
	old := seedRun(t, store, repo, 1, time.Now().Add(-2*time.Hour), 100)
	fresh := seedRun(t, store, repo, 2, time.Now(), 100)

	// Bound the cache at what the newest run alone occupies: the oldest must go
	// and the newest must stay, which is exactly the eviction rule under test.
	_, freshSize, err := fsutil.DirSize(fresh)
	if err != nil {
		t.Fatal(err)
	}
	res, err := store.Prune(PruneOptions{MaxBytes: freshSize})
	if err != nil {
		t.Fatal(err)
	}
	if res.Runs != 1 {
		t.Fatalf("removed %d runs, want 1", res.Runs)
	}
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("oldest run survived: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("newest run was evicted: %v", err)
	}
}

// A run directory with no dated file used to be dated "never" and was immune to
// --max-age, so empty husks accumulated forever. Age now falls back to the
// directory's own mtime, which also keeps a directory created moments ago from
// looking like the oldest thing in the cache.
func TestPruneAgeCoversRunDirsWithNoFiles(t *testing.T) {
	store := New(t.TempDir())
	repo := testRepo()
	oldDir := store.RunDir(repo, 1, 1)
	if err := os.MkdirAll(filepath.Join(oldDir, "jobs"), 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	// The parent's mtime must be set last: creating jobs/ bumps it.
	if err := os.Chtimes(filepath.Join(oldDir, "jobs"), old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(oldDir, old, old); err != nil {
		t.Fatal(err)
	}
	freshDir := store.RunDir(repo, 2, 1)
	if err := os.MkdirAll(filepath.Join(freshDir, "jobs"), 0o700); err != nil {
		t.Fatal(err)
	}

	res, err := store.Prune(PruneOptions{MaxAge: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if res.Runs != 1 {
		t.Fatalf("removed %d runs, want 1", res.Runs)
	}
	if _, err := os.Stat(oldDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("undated old run survived: %v", err)
	}
	if _, err := os.Stat(freshDir); err != nil {
		t.Fatalf("fresh empty run was evicted: %v", err)
	}
}

func TestPruneSweepsOrphanBodiesOnly(t *testing.T) {
	store := New(t.TempDir())
	repo := testRepo()
	dir := seedRun(t, store, repo, 1, time.Now(), 32)
	jobsDir := filepath.Join(dir, "jobs")
	// A body with no record is a crash artifact, but retrieval renames the body
	// into place before writing its record, so only a body older than the
	// retention window is safe to reap.
	orphan := filepath.Join(jobsDir, "2.log")
	if err := os.WriteFile(orphan, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * downloadTempRetention)
	if err := os.Chtimes(orphan, old, old); err != nil {
		t.Fatal(err)
	}
	// A body written moments ago with no record yet may be a download that has
	// not reached SaveLogRecord: pruning it would delete a log retrieval is
	// about to report as committed.
	if err := os.WriteFile(filepath.Join(jobsDir, "4.log"), []byte("in-flight"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A record with no body is a documented state: the log was never retrieved.
	if err := writeJSON(filepath.Join(jobsDir, "3.json"), LogRecord{JobID: 3, State: "unavailable"}); err != nil {
		t.Fatal(err)
	}

	res, err := store.Prune(PruneOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Orphans != 1 {
		t.Fatalf("orphans = %d, want 1", res.Orphans)
	}
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan body survived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(jobsDir, "4.log")); err != nil {
		t.Fatalf("in-flight body was reaped: %v", err)
	}
	if _, err := os.Stat(filepath.Join(jobsDir, "1.log")); err != nil {
		t.Fatalf("a recorded body was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(jobsDir, "3.json")); err != nil {
		t.Fatalf("a record without a body was removed: %v", err)
	}
	if res.Runs != 0 {
		t.Fatalf("an unbounded prune removed %d runs, want 0", res.Runs)
	}
}

// The index must be an accelerator only: a second prune uses the snapshot, and a
// run added after it invalidates the snapshot and falls back to a walk.
func TestPruneIndexStaysCorrect(t *testing.T) {
	store := New(t.TempDir())
	repo := testRepo()
	old := seedRun(t, store, repo, 1, time.Now().Add(-48*time.Hour), 64)

	// First pass walks the cache and writes the index.
	if _, err := store.Prune(PruneOptions{}); err != nil {
		t.Fatal(err)
	}
	if !fsutil.Exists(filepath.Join(store.Root, Version, indexName)) {
		t.Fatal("the first prune did not write an index")
	}

	// Second pass may use the index: the oldest run is still evicted.
	res, err := store.Prune(PruneOptions{MaxAge: 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if res.Runs != 1 {
		t.Fatalf("removed %d runs, want 1", res.Runs)
	}
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old run survived: %v", err)
	}

	// A run created after the snapshot changes the directory count, so the next
	// prune must rebuild instead of trusting stale entries.
	fresh := seedRun(t, store, repo, 2, time.Now(), 64)
	if _, err := store.Prune(PruneOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("a run added after the snapshot was lost: %v", err)
	}
}

// One run removed and another added keeps the directory count identical. The
// snapshot must be recognised as stale by membership, not cardinality, or the
// run that appeared is invisible to that prune pass.
func TestPruneIndexDetectsSwapNotJustCount(t *testing.T) {
	store := New(t.TempDir())
	repo := testRepo()
	old := seedRun(t, store, repo, 1, time.Now().Add(-48*time.Hour), 64)

	// Write a snapshot that mentions run 1.
	if _, err := store.Prune(PruneOptions{}); err != nil {
		t.Fatal(err)
	}

	// Swap the directory out: run 1 disappears, run 2 appears, count unchanged.
	if err := os.RemoveAll(old); err != nil {
		t.Fatal(err)
	}
	fresh := seedRun(t, store, repo, 2, time.Now().Add(-48*time.Hour), 64)

	// Both runs are older than the bound, so a correct pass evicts the survivor.
	res, err := store.Prune(PruneOptions{MaxAge: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if res.Runs != 1 {
		t.Fatalf("removed %d runs, want 1: a count-matching index hid the swapped run", res.Runs)
	}
	if _, err := os.Stat(fresh); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the swapped-in run survived an age-bounded prune: %v", err)
	}
}

// A detached run directory whose deletion failed sits in trash/. Retention must
// be measured from the moment of detachment, which the destination name records:
// a rename preserves the moved directory's own mtime, and that mtime records when
// the run was last written, not when it was detached. It must also count against
// the footprint until it is actually gone.
func TestPruneSweepsStaleTrash(t *testing.T) {
	store := New(t.TempDir())
	holder := filepath.Join(store.Root, "trash", "1234")
	now := time.Now()
	stale := filepath.Join(holder, fmt.Sprintf("%d-oldrunner-1", now.Add(-2*trashRetention).UnixNano()))
	fresh := filepath.Join(holder, fmt.Sprintf("%d-freshrunner-1", now.UnixNano()))
	// Detached a moment ago but last written days ago: old mtime, recent
	// detachment, so it must survive.
	recentDetach := filepath.Join(holder, fmt.Sprintf("%d-oldmtime-1", now.UnixNano()))
	for _, dir := range []string{stale, fresh, recentDetach} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "run.json"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := now.Add(-72 * time.Hour)
	if err := os.Chtimes(recentDetach, old, old); err != nil {
		t.Fatal(err)
	}

	// The bytes are on disk, so the summary must say so.
	info, err := store.Info()
	if err != nil {
		t.Fatal(err)
	}
	if info.Files < 3 || info.Bytes < 6 {
		t.Fatalf("trash not counted: files = %d bytes = %d", info.Files, info.Bytes)
	}

	if _, err := store.Prune(PruneOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale trash survived a prune: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("trash inside its retention was swept: %v", err)
	}
	if _, err := os.Stat(recentDetach); err != nil {
		t.Fatalf("trash detached just now was swept because the run it holds is old: %v", err)
	}
}

// Info has two paths: a full walk and a snapshot read. They must agree, or
// `cache info` would change its answer depending on whether a prune has run.
func TestInfoIndexMatchesWalk(t *testing.T) {
	store := New(t.TempDir())
	repo := testRepo()
	seedRun(t, store, repo, 1, time.Now(), 64)
	seedRun(t, store, repo, 2, time.Now(), 32)

	walked, err := store.Info()
	if err != nil {
		t.Fatal(err)
	}
	if walked.Runs != 2 || walked.Files == 0 || walked.Bytes == 0 {
		t.Fatalf("walk summary = %+v", walked)
	}

	// A prune writes the snapshot, so the next Info can answer from it.
	if _, err := store.Prune(PruneOptions{}); err != nil {
		t.Fatal(err)
	}
	indexed, err := store.Info()
	if err != nil {
		t.Fatal(err)
	}
	if indexed.Runs != walked.Runs || indexed.Files != walked.Files || indexed.Bytes != walked.Bytes {
		t.Fatalf("indexed summary %+v disagrees with walk %+v", indexed, walked)
	}

	// Removing a run invalidates membership: Info must fall back to the walk and
	// stop counting the evicted directory.
	if err := os.RemoveAll(store.RunDir(repo, 1, 1)); err != nil {
		t.Fatal(err)
	}
	after, err := store.Info()
	if err != nil {
		t.Fatal(err)
	}
	if after.Runs != 1 {
		t.Fatalf("after removal: runs = %d, want 1", after.Runs)
	}
}

// A download staging file left by a killed process must be swept once its
// retention lapses, and must count against the footprint until then.
func TestPruneSweepsStaleDownloadTemp(t *testing.T) {
	store := New(t.TempDir())
	tmpDir := filepath.Join(store.Root, "tmp")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(tmpDir, "download-123")
	fresh := filepath.Join(tmpDir, "download-456")
	for _, path := range []string{stale, fresh} {
		if err := os.WriteFile(path, []byte("partial log"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * downloadTempRetention)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}

	info, err := store.Info()
	if err != nil {
		t.Fatal(err)
	}
	if info.Files < 2 || info.Bytes < 11 {
		t.Fatalf("staging files not counted: files = %d bytes = %d", info.Files, info.Bytes)
	}

	if _, err := store.Prune(PruneOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale staging file survived a prune: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("staging file inside its retention was swept: %v", err)
	}
}

// The index is only an accelerator. Random interleavings of writes, external
// removals and prunes must never hide a run from a prune or leave Info
// disagreeing with the filesystem: that is the failure mode a count-only
// snapshot validation allowed, and it only shows up in sequences, not in single
// operations.
func TestPruneIndexRandomizedAgainstFilesystem(t *testing.T) {
	rng := rand.New(rand.NewSource(20261202))
	store := New(t.TempDir())
	repo := testRepo()
	live := map[int64]string{}
	aged := map[string]time.Time{}
	nextID := int64(1)

	for step := 0; step < 150; step++ {
		switch rng.Intn(4) {
		case 0: // a run arrives
			id := nextID
			nextID++
			at := time.Now().Add(-time.Duration(rng.Intn(72)) * time.Hour)
			dir := seedRun(t, store, repo, id, at, 8+rng.Intn(64))
			live[id] = dir
			aged[dir] = at

		case 1: // the directory disappears behind the cache's back
			for id, dir := range live {
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
				delete(live, id)
				delete(aged, dir)
				break
			}

		case 2: // an unbounded prune sweeps and rewrites the snapshot only
			if _, err := store.Prune(PruneOptions{}); err != nil {
				t.Fatal(err)
			}

		case 3: // an age bound must evict exactly what is older than it
			bound := time.Duration(rng.Intn(48)+1) * time.Hour
			cutoff := time.Now().Add(-bound)
			res, err := store.Prune(PruneOptions{MaxAge: bound})
			if err != nil {
				t.Fatal(err)
			}
			const slack = time.Second
			for id, dir := range live {
				_, statErr := os.Stat(dir)
				exists := statErr == nil
				if exists && aged[dir].Before(cutoff.Add(-slack)) && res.Skipped == 0 {
					t.Fatalf("step %d: run %d was older than the %s bound but survived", step, id, bound)
				}
				if !exists {
					if aged[dir].After(cutoff.Add(slack)) {
						t.Fatalf("step %d: run %d was newer than the %s bound but was evicted", step, id, bound)
					}
					delete(live, id)
					delete(aged, dir)
				}
			}
		}

		// Whatever happened, the summary must describe the disk.
		info, err := store.Info()
		if err != nil {
			t.Fatal(err)
		}
		if want := len(live); info.Runs != want {
			t.Fatalf("step %d: Info().Runs = %d, want %d", step, info.Runs, want)
		}
	}
}

func TestPruneOnEmptyCacheIsNoOp(t *testing.T) {
	store := New(t.TempDir())
	res, err := store.Prune(PruneOptions{MaxBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	if res != (PruneResult{}) {
		t.Fatalf("res = %+v, want zero", res)
	}
}

func TestRunETagRoundTrip(t *testing.T) {
	store := New(t.TempDir())
	repo := testRepo()
	run := github.Run{ID: 5, Attempt: 2, Status: "completed", Conclusion: "success"}
	if err := store.SaveRunWithETag(repo, run, `"abc123"`); err != nil {
		t.Fatal(err)
	}
	got, tag, ok, err := store.LoadRunWithETag(repo, 5, 2)
	if err != nil || !ok {
		t.Fatalf("load: ok=%v err=%v", ok, err)
	}
	if got.ID != 5 || tag != `"abc123"` {
		t.Fatalf("got run %+v etag %q", got, tag)
	}
	// The plain loaders must keep working and report no validator when none was
	// stored (an older cache entry).
	if err := store.SaveRun(repo, run); err != nil {
		t.Fatal(err)
	}
	if _, tag, _, err := store.LoadRunWithETag(repo, 5, 2); err != nil || tag != "" {
		t.Fatalf("etag after plain SaveRun = %q err=%v", tag, err)
	}
}

// serialTotals counts the regular files under root one directory entry at a
// time, the way Info did before the walk was parallelised.
func serialTotals(t *testing.T, root string) (files int, size int64) {
	t.Helper()
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			files++
			size += info.Size()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files, size
}

// listRunDirs lists run directories in directory order without using runDirs,
// so the expected order of a walk is established independently of the code
// under test.
func listRunDirs(t *testing.T, runsDir string) []string {
	t.Helper()
	owners, err := os.ReadDir(runsDir)
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, owner := range owners {
		repos, err := os.ReadDir(filepath.Join(runsDir, owner.Name()))
		if err != nil {
			continue
		}
		for _, repo := range repos {
			repoDir := filepath.Join(runsDir, owner.Name(), repo.Name())
			runs, err := os.ReadDir(repoDir)
			if err != nil {
				continue
			}
			for _, run := range runs {
				if run.IsDir() {
					dirs = append(dirs, filepath.Join(repoDir, run.Name()))
				}
			}
		}
	}
	return dirs
}

// TestConcurrentWalkMatchesSerial pins the contract the concurrent walk in
// walkRuns and Info has to keep: many run directories across several owners and
// repos, some holding an orphan body that must be swept, must produce exactly
// what the serial walk produced — every run once, in directory order, with its
// own size, file count and age, the orphans swept and counted, and nothing
// skipped. A worker that wrote into another worker's slot would show up here
// as a swapped path, size or age rather than as a wrong total.
func TestConcurrentWalkMatchesSerial(t *testing.T) {
	store := New(t.TempDir())
	base := time.Now().Add(-72 * time.Hour).Truncate(time.Second)
	seeded := map[string]time.Time{}
	k := 0
	for o := 0; o < 3; o++ {
		for r := 0; r < 2; r++ {
			repo := github.Repo{Owner: fmt.Sprintf("owner%d", o), Name: fmt.Sprintf("repo%d", r)}
			for run := 1; run <= 12; run++ {
				k++
				at := base.Add(time.Duration(k) * time.Minute)
				seedRun(t, store, repo, int64(run), at, 1000+137*run)
				seeded[store.RunDir(repo, int64(run), 1)] = at
			}
		}
	}
	orphans := 0
	for o := 0; o < 3; o++ {
		for r := 0; r < 2; r++ {
			repo := github.Repo{Owner: fmt.Sprintf("owner%d", o), Name: fmt.Sprintf("repo%d", r)}
			path := filepath.Join(store.RunDir(repo, 1, 1), "jobs", "orphan.log")
			if err := os.WriteFile(path, []byte("orphaned body"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, base, base); err != nil {
				t.Fatal(err)
			}
			orphans++
		}
	}
	runsDir := filepath.Join(store.Root, Version)

	// Info first, while the orphans still exist: it must count them.
	wantFiles, wantBytes := serialTotals(t, runsDir)
	info, err := store.Info()
	if err != nil {
		t.Fatal(err)
	}
	if info.Runs != len(seeded) || info.Files != wantFiles || info.Bytes != wantBytes || info.Errors != 0 {
		t.Fatalf("Info = %+v, want runs %d files %d bytes %d errors 0", info, len(seeded), wantFiles, wantBytes)
	}

	owners, err := os.ReadDir(runsDir)
	if err != nil {
		t.Fatal(err)
	}
	var scan pruneScan
	runs, err := store.walkRuns(runsDir, owners, &scan)
	if err != nil {
		t.Fatal(err)
	}
	if scan.orphans != orphans || scan.orphanBytes != int64(orphans*len("orphaned body")) || scan.skipped != 0 {
		t.Fatalf("walk scan = %+v, want %d orphans / %d bytes / 0 skipped", scan, orphans, orphans*len("orphaned body"))
	}
	want := listRunDirs(t, runsDir)
	if len(runs) != len(want) {
		t.Fatalf("walk returned %d runs, want %d", len(runs), len(want))
	}
	for i, dir := range want {
		files, size := serialTotals(t, dir)
		if files != 3 {
			t.Fatalf("%s holds %d files, want 3 (run.json, log, record)", dir, files)
		}
		got := runs[i]
		if got.path != dir {
			t.Fatalf("run %d: path %q, want %q", i, got.path, dir)
		}
		if got.files != files || got.size != size {
			t.Fatalf("%s: files %d size %d, want %d/%d", dir, got.files, got.size, files, size)
		}
		if at := seeded[dir]; got.at.Sub(at).Abs() > time.Second {
			t.Fatalf("%s: at %v, want %v", dir, got.at, at)
		}
	}

	// The walk also feeds eviction: every run is older than the cap, so all of
	// them must go, and the index written afterwards must be empty.
	res, err := store.Prune(PruneOptions{MaxAge: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if res.Runs != len(seeded) || res.Skipped != 0 {
		t.Fatalf("Prune = %+v, want %d runs evicted and none skipped", res, len(seeded))
	}
	after, err := store.Info()
	if err != nil {
		t.Fatal(err)
	}
	if after.Runs != 0 || after.Files != 0 || after.Bytes != 0 {
		t.Fatalf("cache not empty after pruning every run: %+v", after)
	}
}

// TestConcurrentWalkEvictsTheOldestRuns is the size-cap half: with runs of
// distinct ages, the runs that survive a cap must be exactly the newest ones.
// A walk that mixed up which directory held which age would evict the wrong
// logs while still reporting plausible totals.
func TestConcurrentWalkEvictsTheOldestRuns(t *testing.T) {
	store := New(t.TempDir())
	base := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	type seededRun struct {
		dir   string
		at    time.Time
		bytes int64
	}
	var all []seededRun
	k := 0
	for o := 0; o < 4; o++ {
		repo := github.Repo{Owner: fmt.Sprintf("owner%d", o), Name: "repo"}
		for run := 1; run <= 10; run++ {
			k++
			at := base.Add(time.Duration(k) * time.Minute)
			seedRun(t, store, repo, int64(run), at, 500)
			dir := store.RunDir(repo, int64(run), 1)
			_, size := serialTotals(t, dir)
			all = append(all, seededRun{dir: dir, at: at, bytes: size})
		}
	}
	slices.SortFunc(all, func(a, b seededRun) int { return a.at.Compare(b.at) })
	const evict = 12
	var capBytes int64
	for _, r := range all[:evict] {
		capBytes += r.bytes
	}
	total := int64(0)
	for _, r := range all {
		total += r.bytes
	}

	res, err := store.Prune(PruneOptions{MaxBytes: total - capBytes})
	if err != nil {
		t.Fatal(err)
	}
	if res.Runs != evict {
		t.Fatalf("Prune evicted %d runs, want %d", res.Runs, evict)
	}
	// Prune rewrote the index from the walk, so Info now reads it instead of
	// walking: it must still describe exactly what is on disk.
	wantFiles, wantBytes := serialTotals(t, filepath.Join(store.Root, Version))
	// The prune snapshot lives beside the run directories and is not part of
	// the cache content Info reports, in either of its paths.
	if idxInfo, err := os.Stat(store.indexPath()); err == nil {
		wantFiles--
		wantBytes -= idxInfo.Size()
	} else {
		t.Fatalf("prune did not write its index: %v", err)
	}
	info, err := store.Info()
	if err != nil {
		t.Fatal(err)
	}
	if info.Runs != len(all)-evict || info.Files != wantFiles || info.Bytes != wantBytes || info.Errors != 0 {
		t.Fatalf("Info after prune = %+v, want runs %d files %d bytes %d errors 0",
			info, len(all)-evict, wantFiles, wantBytes)
	}
	for i, r := range all {
		_, err := os.Stat(r.dir)
		switch {
		case i < evict && !errors.Is(err, os.ErrNotExist):
			t.Fatalf("old run %d (%s, %v) survived: %v", i, r.dir, r.at, err)
		case i >= evict && err != nil:
			t.Fatalf("new run %d (%s, %v) was evicted: %v", i, r.dir, r.at, err)
		}
	}
}
