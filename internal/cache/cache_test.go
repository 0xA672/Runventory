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

	first := github.Run{ID: 42, Attempt: 1, Conclusion: "failure", HeadSHA: "aaa"}
	second := github.Run{ID: 42, Attempt: 2, Conclusion: "success", HeadSHA: "bbb"}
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
	jobs := []github.Job{{ID: 7, Name: "test-linux", Conclusion: "success"}}
	if err := store.SaveJobs(repo, 42, 1, jobs); err != nil {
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
	if err := store.SaveJobs(repo, 1, 1, []github.Job{{ID: 1}}); err != nil {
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
	if err := store.SaveRun(repo, github.Run{ID: 1, Attempt: 1}); err != nil {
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
	want := filepath.Join("v1", ".._.._etc", "_")
	if !strings.Contains(dir, want) {
		t.Fatalf("dir = %s, want to contain %s", dir, want)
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
