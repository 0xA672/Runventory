package cache

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	want := filepath.Join("v2", ".._.._etc", "_")
	if !strings.Contains(dir, want) {
		t.Fatalf("dir = %s, want to contain %s", dir, want)
	}
}

func TestSanitizeHardening(t *testing.T) {
	cases := map[string]string{
		"NUL":     "_nul",
		"NUL.txt": "_nul.txt",
		"con":     "_con",
		"Com1":    "_com1",
		"lpt9":    "_lpt9",
		"com0":    "com0", // only COM1-COM9 are reserved
		"repo.":   "repo",
		"C:\\tmp": "c__tmp",
		"a b":     "a_b",
		"..":      "_",
		"":        "_",
		"Owner":   "owner",
	}
	for in, want := range cases {
		if got := sanitize(in); got != want {
			t.Fatalf("sanitize(%q) = %q, want %q", in, got, want)
		}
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
