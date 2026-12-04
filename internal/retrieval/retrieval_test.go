package retrieval

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xA672/rnv/internal/cache"
	"github.com/0xA672/rnv/internal/github"
	"github.com/0xA672/rnv/internal/inspection"
)

func makeZip(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(w, content)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// logServer serves job logs by ID for the state matrix test.
func logServer(t *testing.T) *httptest.Server {
	t.Helper()
	zip10 := makeZip(t, map[string]string{"1_test-linux.txt": "linux line 1\nlinux line 2\n"})
	zipRunning := makeZip(t, map[string]string{"1_running.txt": "partial output\n"})
	zipTraversal := makeZip(t, map[string]string{"../escape.txt": "nope\n"})

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/jobs/10/logs"):
			w.Header().Set("Content-Type", "application/zip")
			w.Write(zip10)
		case strings.HasSuffix(r.URL.Path, "/jobs/12/logs"):
			w.WriteHeader(http.StatusOK) // empty body: an empty log is not a failure
		case strings.HasSuffix(r.URL.Path, "/jobs/13/logs"):
			io.WriteString(w, "plain text log\n")
		case strings.HasSuffix(r.URL.Path, "/jobs/14/logs"):
			w.Header().Set("Content-Type", "application/zip")
			w.Write(zipTraversal)
		case strings.HasSuffix(r.URL.Path, "/jobs/15/logs"):
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, "boom")
		case strings.HasSuffix(r.URL.Path, "/jobs/16/logs"):
			w.Header().Set("Content-Type", "application/zip")
			w.Write(zipRunning)
		default:
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"Not Found"}`)
		}
	}))
}

func TestFetchTracksStatePerJob(t *testing.T) {
	srv := logServer(t)
	defer srv.Close()

	c := github.NewClient("")
	c.BaseURL = srv.URL
	c.MaxRetries = 0

	store := cache.New(t.TempDir())
	repo := github.Repo{Owner: "o", Name: "r"}
	run := github.Run{ID: 77, Attempt: 1}
	jobs := []github.Job{
		{ID: 10, Name: "test-linux", Status: "completed", Conclusion: "success"},
		{ID: 11, Name: "expired", Status: "completed", Conclusion: "success"},
		{ID: 12, Name: "empty", Status: "completed", Conclusion: "success"},
		{ID: 13, Name: "plain", Status: "completed", Conclusion: "success"},
		{ID: 14, Name: "evil-archive", Status: "completed", Conclusion: "failure"},
		{ID: 15, Name: "server-error", Status: "completed", Conclusion: "failure"},
		{ID: 16, Name: "running", Status: "in_progress", Conclusion: ""},
	}
	res, err := Fetch(context.Background(), c, store, repo, run, jobs, Options{Concurrency: 4})
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != len(jobs) {
		t.Fatalf("total = %d", res.Total)
	}
	byID := map[int64]JobResult{}
	for _, jr := range res.Jobs {
		byID[jr.Job.ID] = jr
	}
	checks := []struct {
		id    int64
		state State
	}{
		{10, Complete},
		{11, Missing},
		{12, Complete},
		{13, Complete},
		{14, Failed},
		{15, Failed},
		{16, Partial},
	}
	for _, ch := range checks {
		if got := byID[ch.id]; got.State != ch.state {
			t.Fatalf("job %d state = %s (%s), want %s", ch.id, got.State, got.Reason, ch.state)
		}
	}
	if !byID[12].Empty {
		t.Fatal("empty log should be flagged as empty")
	}
	if res.Status != Partial {
		t.Fatalf("overall = %s", res.Status)
	}
	if res.Retrieved != 4 {
		t.Fatalf("retrieved = %d, want 4", res.Retrieved)
	}
	if byID[14].Reason == "" || !strings.Contains(byID[14].Reason, "unsafe") {
		t.Fatalf("unsafe archive reason = %q", byID[14].Reason)
	}

	// The cache keeps the extracted, unmodified log content.
	data, err := os.ReadFile(store.LogPath(repo, run.ID, run.Attempt, 10))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "linux line 1\nlinux line 2\n" {
		t.Fatalf("cached log = %q", data)
	}
	if byID[10].Lines != 2 {
		t.Fatalf("lines = %d", byID[10].Lines)
	}

	// A second fetch reuses the cache for retrieved jobs.
	res2, err := Fetch(context.Background(), c, store, repo, run, jobs, Options{Concurrency: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !res2.Jobs[0].FromCache {
		t.Fatalf("expected cached reuse for job 10: %#v", res2.Jobs[0])
	}
	if res2.Jobs[1].State != Missing || !res2.Jobs[1].FromCache {
		t.Fatalf("missing logs must be negatively cached within the TTL, got %s (fromCache=%v)", res2.Jobs[1].State, res2.Jobs[1].FromCache)
	}
	// Partial logs are re-fetched rather than trusted.
	if res2.Jobs[6].FromCache {
		t.Fatal("partial logs must not be reused from cache")
	}

	// --refresh ignores the cache.
	res3, err := Fetch(context.Background(), c, store, repo, run, jobs, Options{Concurrency: 2, Refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if res3.Jobs[0].FromCache {
		t.Fatal("refresh must bypass the cache")
	}
}

func TestCountLines(t *testing.T) {
	cases := map[string]int{"": 0, "a": 1, "a\n": 1, "a\nb": 2, "a\nb\n": 2, "\n": 1}
	for in, want := range cases {
		if got := CountLines([]byte(in)); got != want {
			t.Fatalf("CountLines(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestFetchCancelledContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		io.WriteString(w, "late\n")
	}))
	defer srv.Close()
	c := github.NewClient("")
	c.BaseURL = srv.URL
	store := cache.New(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := Fetch(ctx, c, store, github.Repo{Owner: "o", Name: "r"}, github.Run{ID: 1, Attempt: 1},
		[]github.Job{{ID: 20, Name: "a", Status: "completed"}}, Options{})
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	// Cancelling before any work still returns a (empty) partial result, not nil.
	if res == nil || res.Total != 1 || res.Retrieved != 0 {
		t.Fatalf("cancelled-before-work result = %#v, want an empty partial result", res)
	}
}

func TestFetchNoJobs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	c := github.NewClient("")
	c.BaseURL = srv.URL
	res, err := Fetch(context.Background(), c, cache.New(t.TempDir()), github.Repo{Owner: "o", Name: "r"},
		github.Run{ID: 1, Attempt: 1}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != 0 || res.Status != Complete {
		t.Fatalf("res = %#v", res)
	}
}

func TestFetchLogTooLarge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, strings.Repeat("x", 2048))
	}))
	defer srv.Close()
	c := github.NewClient("")
	c.BaseURL = srv.URL
	store := cache.New(t.TempDir())
	res, err := Fetch(context.Background(), c, store, github.Repo{Owner: "o", Name: "r"}, github.Run{ID: 1, Attempt: 1},
		[]github.Job{{ID: 30, Name: "huge", Status: "completed", Conclusion: "success"}},
		Options{MaxLogBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if res.Jobs[0].State != Failed || !strings.Contains(res.Jobs[0].Reason, "exceeds") {
		t.Fatalf("expected size failure, got %#v", res.Jobs[0])
	}
}

// A small archive that expands past the cap must fail on the extracted size,
// not be accepted because the compressed payload was small.
func TestFetchEnforcesCapOnExtractedZip(t *testing.T) {
	zipBig := makeZip(t, map[string]string{"1_big.txt": strings.Repeat("a", 4096)})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/zip")
		w.Write(zipBig)
	}))
	defer srv.Close()

	c := github.NewClient("")
	c.BaseURL = srv.URL
	c.MaxRetries = 0
	store := cache.New(t.TempDir())
	repo := github.Repo{Owner: "o", Name: "r"}
	run := github.Run{ID: 9, Attempt: 1}
	res, err := Fetch(context.Background(), c, store, repo, run,
		[]github.Job{{ID: 50, Name: "big", Status: "completed", Conclusion: "success"}},
		Options{MaxLogBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if res.Jobs[0].State != Failed {
		t.Fatalf("state = %s (%s)", res.Jobs[0].State, res.Jobs[0].Reason)
	}
	if !strings.Contains(res.Jobs[0].Reason, "exceeds") {
		t.Fatalf("reason = %q", res.Jobs[0].Reason)
	}
	if _, err := os.Stat(store.LogPath(repo, run.ID, 1, 50)); !os.IsNotExist(err) {
		t.Fatalf("rejected log was left on disk: %v", err)
	}
	if res.Status != Failed {
		t.Fatalf("overall = %s", res.Status)
	}
}

// Only a complete record is a cache hit; unknown or partial states are fetched
// again instead of being trusted.
func TestFetchRefetchesUnknownCacheState(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		io.WriteString(w, "fresh\n")
	}))
	defer srv.Close()

	c := github.NewClient("")
	c.BaseURL = srv.URL
	c.MaxRetries = 0
	store := cache.New(t.TempDir())
	repo := github.Repo{Owner: "o", Name: "r"}
	run := github.Run{ID: 11, Attempt: 1}
	seed := cache.LogRecord{JobID: 60, JobName: "x", State: "future-state", Bytes: 4, Lines: 1}
	if err := store.SaveLog(repo, run.ID, 1, seed, []byte("old\n")); err != nil {
		t.Fatal(err)
	}

	res, err := Fetch(context.Background(), c, store, repo, run,
		[]github.Job{{ID: 60, Name: "x", Status: "completed", Conclusion: "success"}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("unknown cache state was trusted; requests = %d", got)
	}
	jr := res.Jobs[0]
	if jr.FromCache || jr.State != Complete {
		t.Fatalf("result = %#v", jr)
	}
	data, err := os.ReadFile(store.LogPath(repo, run.ID, 1, 60))
	if err != nil || string(data) != "fresh\n" {
		t.Fatalf("content = %q err %v", data, err)
	}
}

// A payload that merely starts with "PK" but is not a ZIP archive must be
// stored as a plain log, byte for byte, and reported as non-archive.
func TestZipMagicDetection(t *testing.T) {
	cases := []struct {
		head []byte
		want bool
	}{
		{[]byte("PK\x03\x04"), true},
		{[]byte("PK\x05\x06"), true},
		{[]byte("PK\x07\x08"), true},
		{[]byte("PK\x03\x05"), false},
		{[]byte("PK"), false},
		{[]byte("plain"), false},
		{[]byte(""), false},
	}
	for _, tc := range cases {
		if got := isZipMagic(tc.head, len(tc.head)); got != tc.want {
			t.Fatalf("isZipMagic(%q) = %v, want %v", tc.head, got, tc.want)
		}
	}
}

// The download is classified from the bytes it already streamed, so a plain log
// is written to the cache verbatim without being reopened for sniffing.
func TestPlainLogStartingWithPKIsStoredVerbatim(t *testing.T) {
	payload := "PK not really a zip archive\nsecond line\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, payload)
	}))
	defer srv.Close()

	c := github.NewClient("")
	c.BaseURL = srv.URL
	c.MaxRetries = 0
	store := cache.New(t.TempDir())
	repo := github.Repo{Owner: "o", Name: "r"}
	run := github.Run{ID: 5, Attempt: 1}
	jobs := []github.Job{{ID: 9, Name: "plain", Status: "completed", Conclusion: "success"}}

	res, err := Fetch(context.Background(), c, store, repo, run, jobs, Options{Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	got := res.Jobs[0]
	if got.State != Complete {
		t.Fatalf("state = %s (%s)", got.State, got.Reason)
	}
	if got.FromArchive {
		t.Fatal("a non-archive payload was reported as an archive")
	}
	data, err := os.ReadFile(got.Path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != payload {
		t.Fatalf("stored %q, want %q", data, payload)
	}
	if got.Lines != 2 {
		t.Fatalf("lines = %d, want 2", got.Lines)
	}
}

// A plain log is classified from the bytes it already streams, so it must be
// written exactly once, straight into its staging file. A leftover download-*
// in tmp/ would mean the old two-pass pipeline is back.
func TestPlainLogIsWrittenOnceWithNoTempCopy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "first line\nsecond line\n")
	}))
	defer srv.Close()

	c := github.NewClient("")
	c.BaseURL = srv.URL
	c.MaxRetries = 0
	store := cache.New(t.TempDir())
	repo := github.Repo{Owner: "o", Name: "r"}
	run := github.Run{ID: 21, Attempt: 1}

	res, err := Fetch(context.Background(), c, store, repo, run,
		[]github.Job{{ID: 70, Name: "plain", Status: "completed", Conclusion: "success"}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Jobs[0].State != Complete {
		t.Fatalf("state = %s (%s)", res.Jobs[0].State, res.Jobs[0].Reason)
	}
	entries, err := os.ReadDir(filepath.Join(store.Root, "tmp"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, e := range entries {
		t.Fatalf("plain log left a temporary copy: %s", e.Name())
	}
	// The staging sweep must have nothing to do either: no .log-* survives a
	// committed retrieval.
	logDir, err := os.ReadDir(store.LogDir(repo, run.ID, 1))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range logDir {
		if strings.HasPrefix(e.Name(), ".log-") {
			t.Fatalf("staging file survived commit: %s", e.Name())
		}
	}
}

// The record is written before the body is renamed into place. If the rename
// fails, the record must not keep claiming a log that is not there: the next
// run would treat it as a hit and read a missing file.
func TestCommitFailureIsRecordedNotClaimed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "content\n")
	}))
	defer srv.Close()

	c := github.NewClient("")
	c.BaseURL = srv.URL
	c.MaxRetries = 0
	store := cache.New(t.TempDir())
	repo := github.Repo{Owner: "o", Name: "r"}
	run := github.Run{ID: 22, Attempt: 1}
	// A directory at the final path makes the rename fail on every platform.
	if err := os.MkdirAll(store.LogPath(repo, run.ID, 1, 71), 0o700); err != nil {
		t.Fatal(err)
	}

	res, err := Fetch(context.Background(), c, store, repo, run,
		[]github.Job{{ID: 71, Name: "job", Status: "completed", Conclusion: "success"}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Jobs[0].State != Failed {
		t.Fatalf("state = %s, want failed", res.Jobs[0].State)
	}
	rec, ok, err := store.LoadLogRecord(repo, run.ID, 1, 71)
	if err != nil || !ok {
		t.Fatalf("record missing: ok=%v err=%v", ok, err)
	}
	if rec.State == "complete" {
		t.Fatalf("record still claims a committed log: %#v", rec)
	}
	// Nothing staged may be left behind either.
	logDir, err := os.ReadDir(store.LogDir(repo, run.ID, 1))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range logDir {
		if strings.HasPrefix(e.Name(), ".log-") {
			t.Fatalf("failed commit left a staging file: %s", e.Name())
		}
	}
}

// A finished job's log is immutable, so a stored validator turns a re-check into
// a 304 instead of another full transfer.
func TestRefreshUsesBodyETag(t *testing.T) {
	var (
		mu      sync.Mutex
		seen    []string
		payload = "cached line one\ncached line two\n"
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("If-None-Match"))
		mu.Unlock()
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		io.WriteString(w, payload)
	}))
	defer srv.Close()

	c := github.NewClient("")
	c.BaseURL = srv.URL
	c.MaxRetries = 0
	store := cache.New(t.TempDir())
	repo := github.Repo{Owner: "o", Name: "r"}
	run := github.Run{ID: 23, Attempt: 1}
	jobs := []github.Job{{ID: 72, Name: "job", Status: "completed", Conclusion: "success"}}

	first, err := Fetch(context.Background(), c, store, repo, run, jobs, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if first.Jobs[0].State != Complete || first.Jobs[0].FromCache {
		t.Fatalf("first fetch = %#v", first.Jobs[0])
	}
	rec, _, err := store.LoadLogRecord(repo, run.ID, 1, 72)
	if err != nil {
		t.Fatal(err)
	}
	if rec.BodyETag != `"v1"` {
		t.Fatalf("stored validator = %q", rec.BodyETag)
	}

	second, err := Fetch(context.Background(), c, store, repo, run, jobs, Options{Refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	got := second.Jobs[0]
	if got.State != Complete || !got.FromCache {
		t.Fatalf("refetch = %#v", got)
	}
	if got.Bytes != int64(len(payload)) || got.Lines != 2 {
		t.Fatalf("304 result loses the cached measurements: %#v", got)
	}
	mu.Lock()
	sent := append([]string(nil), seen...)
	mu.Unlock()
	if len(sent) != 2 || sent[0] != "" || sent[1] != `"v1"` {
		t.Fatalf("conditional headers = %#v", sent)
	}
}

// A retrieved log must come back with a sparse line index that describes the
// stored bytes, and the index must survive the cache round trip: a chunked
// scan of a cached log uses it instead of re-reading the file.
func TestFetchRecordsLineIndex(t *testing.T) {
	// A log well past several index steps, with a line longer than one step so
	// marks can share a boundary, and no trailing newline.
	var b strings.Builder
	for b.Len() < 3*inspection.LineIndexStep {
		fmt.Fprintf(&b, "line %d of the job log\n", b.Len())
		if b.Len() > inspection.LineIndexStep && b.Len() < 2*inspection.LineIndexStep {
			b.WriteString(strings.Repeat("x", inspection.LineIndexStep+12345) + "\n")
		}
	}
	content := strings.TrimSuffix(b.String(), "\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/jobs/21/logs") {
			io.WriteString(w, content)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"message":"Not Found"}`)
	}))
	defer srv.Close()

	c := github.NewClient("")
	c.BaseURL = srv.URL
	c.MaxRetries = 0
	store := cache.New(t.TempDir())
	repo := github.Repo{Owner: "o", Name: "r"}
	run := github.Run{ID: 78, Attempt: 1}
	jobs := []github.Job{{ID: 21, Name: "big", Status: "completed", Conclusion: "success"}}

	check := func(jr JobResult, from string) {
		t.Helper()
		if len(jr.LineIndex) == 0 {
			t.Fatalf("%s: no line index", from)
		}
		data := []byte(content)
		if int64(len(data)) != jr.Bytes {
			t.Fatalf("%s: bytes = %d, want %d", from, jr.Bytes, len(data))
		}
		prev := inspection.LineIndexEntry{Offset: 0, Line: 1}
		for i, e := range jr.LineIndex {
			if e.Offset <= prev.Offset || e.Line <= prev.Line || e.Offset >= jr.Bytes {
				t.Fatalf("%s: entry %d = %+v is not strictly increasing inside the file (prev %+v)", from, i, e, prev)
			}
			if data[e.Offset-1] != '\n' {
				t.Fatalf("%s: entry %d offset %d is not a line start", from, i, e.Offset)
			}
			if want := int64(bytes.Count(data[:e.Offset], []byte{'\n'})) + 1; e.Line != want {
				t.Fatalf("%s: entry %d line = %d, want %d", from, i, e.Line, want)
			}
			prev = e
		}
		// The line count the record reports must agree with the index's view.
		if want := int64(bytes.Count(data, []byte{'\n'})) + 1; int64(jr.Lines) != want {
			t.Fatalf("%s: lines = %d, want %d", from, jr.Lines, want)
		}
	}

	res, err := Fetch(context.Background(), c, store, repo, run, jobs, Options{Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	check(res.Jobs[0], "fresh download")

	rec, ok, err := store.LoadLogRecord(repo, run.ID, run.Attempt, 21)
	if err != nil || !ok {
		t.Fatalf("load record: ok=%v err=%v", ok, err)
	}
	if len(rec.LineIndex) != len(res.Jobs[0].LineIndex) {
		t.Fatalf("record has %d entries, result has %d", len(rec.LineIndex), len(res.Jobs[0].LineIndex))
	}

	res2, err := Fetch(context.Background(), c, store, repo, run, jobs, Options{Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !res2.Jobs[0].FromCache {
		t.Fatal("expected a cache hit")
	}
	check(res2.Jobs[0], "cache hit")
}

// A8: a typed 404 is negatively cached for a short TTL so a report regenerated
// in a loop does not re-issue the redirect+404 per expired log; a transient
// failure is not cached; --refresh and an expired TTL both re-request.
func TestFetchNegativeCachesMissing(t *testing.T) {
	var missingHits, failedHits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/jobs/40/logs"):
			missingHits.Add(1)
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"Not Found"}`)
		case strings.HasSuffix(r.URL.Path, "/jobs/41/logs"):
			failedHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, "boom")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := github.NewClient("")
	c.BaseURL = srv.URL
	c.MaxRetries = 0
	store := cache.New(t.TempDir())
	repo := github.Repo{Owner: "o", Name: "r"}
	run := github.Run{ID: 90, Attempt: 1}
	jobs := []github.Job{
		{ID: 40, Name: "expired", Status: "completed", Conclusion: "success"},
		{ID: 41, Name: "server-error", Status: "completed", Conclusion: "failure"},
	}
	fetch := func(opt Options) *Result {
		t.Helper()
		res, err := Fetch(context.Background(), c, store, repo, run, jobs, opt)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := fetch(Options{Concurrency: 1})
	if res.Jobs[0].State != Missing || res.Jobs[1].State != Failed {
		t.Fatalf("states = %s, %s", res.Jobs[0].State, res.Jobs[1].State)
	}
	if missingHits.Load() != 1 || failedHits.Load() != 1 {
		t.Fatalf("first fetch hits: missing=%d failed=%d", missingHits.Load(), failedHits.Load())
	}
	res2 := fetch(Options{Concurrency: 1})
	if !res2.Jobs[0].FromCache || res2.Jobs[0].State != Missing {
		t.Fatalf("negative cache hit expected: %#v", res2.Jobs[0])
	}
	if missingHits.Load() != 1 {
		t.Fatalf("missing re-requested within TTL: %d", missingHits.Load())
	}
	if res2.Jobs[1].FromCache || failedHits.Load() != 2 {
		t.Fatalf("transient failure must be re-attempted: fromCache=%v hits=%d", res2.Jobs[1].FromCache, failedHits.Load())
	}
	fetch(Options{Concurrency: 1, Refresh: true})
	if missingHits.Load() != 2 {
		t.Fatalf("refresh must re-request the miss: %d", missingHits.Load())
	}
	rec, ok, err := store.LoadLogRecord(repo, run.ID, 1, 40)
	if err != nil || !ok {
		t.Fatalf("load: ok=%v err=%v", ok, err)
	}
	rec.RetrievedAt = time.Now().Add(-2 * missingTTL)
	if err := store.SaveLogRecord(repo, run.ID, 1, rec); err != nil {
		t.Fatal(err)
	}
	fetch(Options{Concurrency: 1})
	if missingHits.Load() != 3 {
		t.Fatalf("expired TTL must re-request: %d", missingHits.Load())
	}
}

// A3: a cancelled Fetch returns the jobs that completed before the cancel, not
// nil, so the caller keeps the "already cached" information.
func TestFetchCancelledReturnsPartial(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "line one\nline two\n")
	}))
	defer srv.Close()
	c := github.NewClient("")
	c.BaseURL = srv.URL
	c.MaxRetries = 0
	store := cache.New(t.TempDir())
	repo := github.Repo{Owner: "o", Name: "r"}
	run := github.Run{ID: 91, Attempt: 1}
	jobs := []github.Job{
		{ID: 50, Name: "first", Status: "completed", Conclusion: "success"},
		{ID: 51, Name: "second", Status: "completed", Conclusion: "success"},
		{ID: 52, Name: "third", Status: "completed", Conclusion: "success"},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var once sync.Once
	res, err := Fetch(ctx, c, store, repo, run, jobs, Options{
		Concurrency: 1,
		OnResult:    func(JobResult) { once.Do(cancel) },
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if res == nil {
		t.Fatal("cancelled Fetch discarded the partial result")
	}
	if res.Jobs[0].State != Complete {
		t.Fatalf("first job should be complete in the partial result: %#v", res.Jobs[0])
	}
	if res.Retrieved < 1 {
		t.Fatalf("partial result lost the completed job: %#v", res)
	}
}

// A2 (load-time): an index that disagrees with the record's independent line
// total is dropped on a cache hit, so the chunked scan falls back to counting
// rather than trusting wrong line numbers. A consistent index is kept.
func TestFetchDropsInconsistentLineIndex(t *testing.T) {
	var b strings.Builder
	for b.Len() < 3*inspection.LineIndexStep {
		fmt.Fprintf(&b, "line %d of the job log\n", b.Len())
	}
	content := b.String()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, content)
	}))
	defer srv.Close()
	c := github.NewClient("")
	c.BaseURL = srv.URL
	c.MaxRetries = 0
	store := cache.New(t.TempDir())
	repo := github.Repo{Owner: "o", Name: "r"}
	run := github.Run{ID: 92, Attempt: 1}
	jobs := []github.Job{{ID: 60, Name: "big", Status: "completed", Conclusion: "success"}}
	res, err := Fetch(context.Background(), c, store, repo, run, jobs, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Jobs[0].LineIndex) == 0 {
		t.Fatal("expected an index")
	}
	res2, err := Fetch(context.Background(), c, store, repo, run, jobs, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !res2.Jobs[0].FromCache || len(res2.Jobs[0].LineIndex) == 0 {
		t.Fatalf("consistent cache hit dropped the index: %#v", res2.Jobs[0])
	}
	rec, _, err := store.LoadLogRecord(repo, run.ID, 1, 60)
	if err != nil {
		t.Fatal(err)
	}
	rec.Lines = 1 // the index's last entry now names a line past the total
	if err := store.SaveLogRecord(repo, run.ID, 1, rec); err != nil {
		t.Fatal(err)
	}
	res3, err := Fetch(context.Background(), c, store, repo, run, jobs, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !res3.Jobs[0].FromCache {
		t.Fatal("expected a cache hit")
	}
	if len(res3.Jobs[0].LineIndex) != 0 {
		t.Fatalf("inconsistent index must be dropped: %d entries", len(res3.Jobs[0].LineIndex))
	}
}

// A6: a 304 on a previously-Partial log whose job has since completed keeps the
// Partial state (the bytes really are the partial ones) but refreshes the reason
// so it no longer asserts the job is still running.
func TestFetch304PartialReason(t *testing.T) {
	payload := "partial output\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		io.WriteString(w, payload)
	}))
	defer srv.Close()
	c := github.NewClient("")
	c.BaseURL = srv.URL
	c.MaxRetries = 0
	store := cache.New(t.TempDir())
	repo := github.Repo{Owner: "o", Name: "r"}
	run := github.Run{ID: 93, Attempt: 1}
	running := []github.Job{{ID: 70, Name: "job", Status: "in_progress"}}
	first, err := Fetch(context.Background(), c, store, repo, run, running, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if first.Jobs[0].State != Partial {
		t.Fatalf("running job should be Partial: %#v", first.Jobs[0])
	}
	completed := []github.Job{{ID: 70, Name: "job", Status: "completed", Conclusion: "success"}}
	second, err := Fetch(context.Background(), c, store, repo, run, completed, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := second.Jobs[0]
	if got.State != Partial {
		t.Fatalf("304 must not promote Partial to Complete: %#v", got)
	}
	if !got.FromCache {
		t.Fatalf("304 should be a cache hit: %#v", got)
	}
	if got.Reason != "log unchanged since last retrieval, when the job had not completed" {
		t.Fatalf("stale or wrong reason: %q", got.Reason)
	}
}
