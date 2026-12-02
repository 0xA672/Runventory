package cache

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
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
	// Inputs that sanitize losslessly keep their plain form.
	unchanged := map[string]string{
		"com0":  "com0", // only COM1-COM9 are reserved
		"Owner": "owner",
		"a-b_c": "a-b_c",
	}
	for in, want := range unchanged {
		if got := sanitize(in); got != want {
			t.Fatalf("sanitize(%q) = %q, want %q", in, got, want)
		}
	}

	// A lossy transform must stay injective: no two distinct inputs may map to
	// one component, or the cache would serve one repo's data for another's.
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
	// Unicode letters and digits survive, so distinct names stay distinct
	// without needing a digest at all.
	if got := sanitize("仓库"); got != "仓库" {
		t.Fatalf("sanitize(仓库) = %q, want it preserved", got)
	}
	if got := sanitize("Ünïcode"); got != "ünïcode" {
		t.Fatalf("sanitize(Ünïcode) = %q, want %q", got, "ünïcode")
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

// A user-supplied --repo must land on the same directory the API-canonicalised
// name produced, or the cache silently misses.
func TestRunDirIsCaseFolded(t *testing.T) {
	store := New("/root")
	lower := store.RunDir(github.Repo{Owner: "owner", Name: "repo"}, 1, 1)
	mixed := store.RunDir(github.Repo{Owner: "Owner", Name: "Repo"}, 1, 1)
	if lower != mixed {
		t.Fatalf("case-folded dirs differ:\n%s\n%s", lower, mixed)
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

func TestPruneSweepsOrphanBodiesOnly(t *testing.T) {
	store := New(t.TempDir())
	repo := testRepo()
	dir := seedRun(t, store, repo, 1, time.Now(), 32)
	jobsDir := filepath.Join(dir, "jobs")
	// A body with no record is a crash artifact.
	if err := os.WriteFile(filepath.Join(jobsDir, "2.log"), []byte("orphan"), 0o600); err != nil {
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
	if _, err := os.Stat(filepath.Join(jobsDir, "2.log")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan body survived: %v", err)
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
