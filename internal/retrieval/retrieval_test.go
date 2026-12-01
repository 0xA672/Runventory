package retrieval

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/runventory/rnv/internal/cache"
	"github.com/runventory/rnv/internal/github"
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
	if res2.Jobs[1].State != Missing {
		t.Fatalf("missing logs must be re-attempted, got %s", res2.Jobs[1].State)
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
	_, err := Fetch(ctx, c, store, github.Repo{Owner: "o", Name: "r"}, github.Run{ID: 1, Attempt: 1},
		[]github.Job{{ID: 20, Name: "a", Status: "completed"}}, Options{})
	if err == nil {
		t.Fatal("expected cancellation error")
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
	if !strings.Contains(res.Warnings[0], "huge") {
		t.Fatalf("warning missing: %#v", res.Warnings)
	}
}
