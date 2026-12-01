package github

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testClient(t *testing.T, base string) *Client {
	t.Helper()
	c := NewClient("test-token")
	c.BaseURL = base
	c.MaxRetries = 1
	c.RetryBase = time.Millisecond
	c.MaxWait = 5 * time.Millisecond
	c.MaxPages = 3
	return c
}

func TestListRunsPagination(t *testing.T) {
	var (
		mu    sync.Mutex
		pages []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("authorization = %q", got)
		}
		if r.Header.Get("X-GitHub-Api-Version") == "" {
			t.Error("missing API version header")
		}
		page := r.URL.Query().Get("page")
		mu.Lock()
		pages = append(pages, page)
		mu.Unlock()
		switch page {
		case "1":
			io.WriteString(w, `{"total_count":3,"workflow_runs":[
				{"id":1,"head_sha":"a1","head_branch":"main","conclusion":"failure","created_at":"2026-01-01T00:00:00Z"},
				{"id":2,"head_sha":"a2","head_branch":"main","conclusion":"success","created_at":"2026-01-02T00:00:00Z"}]}`)
		case "2":
			io.WriteString(w, `{"total_count":3,"workflow_runs":[
				{"id":3,"head_sha":"a3","head_branch":"main","conclusion":"success","created_at":"2026-01-03T00:00:00Z"}]}`)
		default:
			io.WriteString(w, `{"total_count":3,"workflow_runs":[]}`)
		}
	}))
	defer srv.Close()

	c := testClient(t, srv.URL)
	runs, err := c.ListRuns(context.Background(), Repo{Owner: "o", Name: "r"}, RunFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 3 {
		t.Fatalf("got %d runs, want 3 (pages %v)", len(runs), pages)
	}
}

func TestListRunsServerFilters(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		io.WriteString(w, `{"total_count":0,"workflow_runs":[]}`)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	if _, err := c.ListRuns(context.Background(), Repo{Owner: "o", Name: "r"}, RunFilter{
		Branch: "main", Event: "pull_request", HeadSHA: "abc123",
	}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"branch=main", "event=pull_request", "head_sha=abc123", "per_page=100"} {
		if !strings.Contains(gotQuery, want) {
			t.Fatalf("query %q missing %q", gotQuery, want)
		}
	}
}

func TestListJobsPaginationAndAttempt(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		page := r.URL.Query().Get("page")
		if page == "1" {
			io.WriteString(w, `{"total_count":2,"jobs":[{"id":10,"name":"a","status":"completed","conclusion":"success"}]}`)
			return
		}
		io.WriteString(w, `{"total_count":2,"jobs":[{"id":11,"name":"b","status":"completed","conclusion":"failure"}]}`)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	jobs, err := c.ListJobs(context.Background(), Repo{Owner: "o", Name: "r"}, 99, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2 {
		t.Fatalf("got %d jobs", len(jobs))
	}
	if want := "/repos/o/r/actions/runs/99/attempts/2/jobs"; path != want {
		t.Fatalf("path = %q, want %q", path, want)
	}
}

func TestAuthFailureIsTypedAndHidesToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"message":"Bad credentials"}`)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	_, err := c.GetRun(context.Background(), Repo{Owner: "o", Name: "r"}, 1, 0)
	if !IsKind(err, KindAuth) {
		t.Fatalf("err = %v, want KindAuth", err)
	}
	if strings.Contains(err.Error(), "test-token") {
		t.Fatalf("token leaked in error: %v", err)
	}
	if !strings.Contains(err.Error(), "GH_TOKEN") {
		t.Fatalf("expected an actionable hint, got %v", err)
	}
}

func TestNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"message":"Not Found"}`)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	_, err := c.GetRun(context.Background(), Repo{Owner: "o", Name: "r"}, 1, 0)
	if !IsKind(err, KindNotFound) {
		t.Fatalf("err = %v, want KindNotFound", err)
	}
}

func TestRateLimitRetriesThenSucceeds(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"message":"API rate limit exceeded"}`)
			return
		}
		io.WriteString(w, `{"id":5,"run_attempt":1}`)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	run, err := c.GetRun(context.Background(), Repo{Owner: "o", Name: "r"}, 5, 0)
	if err != nil {
		t.Fatal(err)
	}
	if run.ID != 5 || atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("run = %#v calls = %d", run, calls)
	}
}

func TestRateLimitExhausted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"message":"API rate limit exceeded"}`)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	c.MaxRetries = 0
	_, err := c.GetRun(context.Background(), Repo{Owner: "o", Name: "r"}, 5, 0)
	if !IsKind(err, KindRateLimit) {
		t.Fatalf("err = %v, want KindRateLimit", err)
	}
}

func TestServerErrorRetriedThenFails(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadGateway)
		io.WriteString(w, "bad gateway")
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	c.MaxRetries = 2
	_, err := c.GetRun(context.Background(), Repo{Owner: "o", Name: "r"}, 5, 0)
	if err == nil {
		t.Fatal("expected failure")
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Fatalf("calls = %d, want 3", got)
	}
}

func zipBody(t *testing.T, entries map[string]string) []byte {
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

func TestDownloadJobLogFollowsRedirectWithoutToken(t *testing.T) {
	payload := zipBody(t, map[string]string{"1_job.txt": "hello log\n"})
	var blobAuth string
	blob := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		blobAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/zip")
		w.Write(payload)
	}))
	defer blob.Close()

	var apiAuth string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiAuth = r.Header.Get("Authorization")
		http.Redirect(w, r, blob.URL+"/blob", http.StatusFound)
	}))
	defer api.Close()

	c := testClient(t, api.URL)
	body, err := c.DownloadJobLog(context.Background(), Repo{Owner: "o", Name: "r"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload mismatch (%d bytes)", len(got))
	}
	if apiAuth != "Bearer test-token" {
		t.Fatalf("API request missing token: %q", apiAuth)
	}
	if blobAuth != "" {
		t.Fatalf("token forwarded to storage host: %q", blobAuth)
	}
}

func TestDownloadJobLogNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"message":"Not Found"}`)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	if _, err := c.DownloadJobLog(context.Background(), Repo{Owner: "o", Name: "r"}, 10); !IsKind(err, KindNotFound) {
		t.Fatalf("err = %v, want KindNotFound", err)
	}
}

func TestDownloadJobLogRetriesServerError(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, "try again")
			return
		}
		io.WriteString(w, "plain log\n")
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	body, err := c.DownloadJobLog(context.Background(), Repo{Owner: "o", Name: "r"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	data, _ := io.ReadAll(body)
	if string(data) != "plain log\n" || atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("data = %q calls = %d", data, calls)
	}
}

func TestPathEscaping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.EscapedPath(), "/repos/o/r/actions/runs") {
			t.Errorf("path = %q", r.URL.EscapedPath())
		}
		io.WriteString(w, `{"total_count":0,"workflow_runs":[]}`)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	if _, err := c.ListRuns(context.Background(), Repo{Owner: "o", Name: "r"}, RunFilter{}); err != nil {
		t.Fatal(err)
	}
}

func TestInvalidRepoRejectedBeforeRequest(t *testing.T) {
	c := NewClient("")
	if _, err := c.GetRun(context.Background(), Repo{Owner: "", Name: ""}, 1, 0); err == nil {
		t.Fatal("expected validation error")
	}
	// PathEscape leaves dots alone, so these would traverse at a proxy.
	for _, name := range []string{".", "..", ".git", "..secret"} {
		if _, err := c.GetRun(context.Background(), Repo{Owner: "o", Name: name}, 1, 0); err == nil {
			t.Fatalf("repo name %q was accepted", name)
		}
	}
}

func TestRateLimitWaitParsing(t *testing.T) {
	h := http.Header{}
	h.Set("Retry-After", "2")
	d, ok := rateLimitWait(h, time.Now())
	if !ok || d != 2*time.Second {
		t.Fatalf("retry-after seconds: %v %v", d, ok)
	}
	h = http.Header{}
	h.Set("X-RateLimit-Remaining", "0")
	h.Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(30*time.Second).Unix(), 10))
	if d, ok = rateLimitWait(h, time.Now()); !ok || d <= 0 {
		t.Fatalf("reset header: %v %v", d, ok)
	}
	h = http.Header{}
	if _, ok = rateLimitWait(h, time.Now()); ok {
		t.Fatal("no rate limit headers should not be treated as limited")
	}
}

func TestMessageFromBodyTruncates(t *testing.T) {
	long := strings.Repeat("x", 1000)
	msg := messageFromBody([]byte(long), "fallback")
	if len(msg) > 320 || !strings.HasSuffix(msg, "…") {
		t.Fatalf("message not truncated: %d", len(msg))
	}
	if got := messageFromBody(nil, "fallback"); got != "fallback" {
		t.Fatalf("fallback = %q", got)
	}
}

// A large retry budget must never turn backoff into a zero or negative delay,
// which would spin through the remaining attempts.
func TestBackoffBoundedForLargeAttempts(t *testing.T) {
	c := NewClient("")
	c.RetryBase = time.Millisecond
	c.MaxWait = 5 * time.Second
	for _, attempt := range []int{-1, 0, 10, 63, 64, 1000} {
		if d := c.backoff(attempt); d <= 0 || d > c.MaxWait {
			t.Fatalf("backoff(%d) = %v, want (0, %v]", attempt, d, c.MaxWait)
		}
	}
}

func TestSecondaryRateLimitIsRetried(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"message":"You have exceeded a secondary rate limit"}`)
			return
		}
		io.WriteString(w, `{"id":7,"run_attempt":1}`)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	run, err := c.GetRun(context.Background(), Repo{Owner: "o", Name: "r"}, 7, 0)
	if err != nil {
		t.Fatal(err)
	}
	if run.ID != 7 || atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("run = %#v calls = %d", run, calls)
	}
}

// A 403 naming a secondary limit is a rate limit, not a bad token.
func TestSecondaryRateLimitExhaustedIsRateLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"message":"You have exceeded a secondary rate limit"}`)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	c.MaxRetries = 0
	_, err := c.GetRun(context.Background(), Repo{Owner: "o", Name: "r"}, 7, 0)
	if !IsKind(err, KindRateLimit) {
		t.Fatalf("err = %v, want KindRateLimit", err)
	}
}

// A bare 429 (no Retry-After, no X-RateLimit-*) must still be retried.
func TestTooManyRequestsWithoutHeadersIsRetried(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"message":"slow down"}`)
			return
		}
		io.WriteString(w, `{"id":11,"run_attempt":1}`)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	run, err := c.GetRun(context.Background(), Repo{Owner: "o", Name: "r"}, 11, 0)
	if err != nil {
		t.Fatal(err)
	}
	if run.ID != 11 || atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("run = %#v calls = %d", run, calls)
	}
}

// Log bodies must not inherit the JSON client's whole-request timeout, and the
// download client must still strip the token on cross-host redirects.
func TestDownloadClientIsSeparateFromJSONClient(t *testing.T) {
	c := NewClient("tok")
	if c.HTTP.Timeout == 0 {
		t.Fatal("JSON client should keep a whole-request timeout")
	}
	dc := c.downloadClient()
	if dc.Timeout != 0 {
		t.Fatalf("download client timeout = %v, want none", dc.Timeout)
	}
	if dc.CheckRedirect == nil {
		t.Fatal("download client must set CheckRedirect to strip tokens cross-host")
	}
	if dc == c.HTTP {
		t.Fatal("download client must not reuse the JSON client")
	}
}

func TestDownloadJobLogReadsSlowBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		for _, part := range []string{"one", "two", "three"} {
			io.WriteString(w, part)
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(5 * time.Millisecond)
		}
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	rc, err := c.DownloadJobLog(context.Background(), Repo{Owner: "o", Name: "r"}, 5)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	body, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "onetwothree" {
		t.Fatalf("body = %q", body)
	}
}

// Pagination stops when Link says there is no next page, even if total_count
// is inconsistent with what was returned.
func TestListRunsStopsWhenLinkHasNoNext(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			w.Header().Set("Link", `</x?page=2>; rel="next"`)
			io.WriteString(w, `{"total_count":99,"workflow_runs":[{"id":1,"name":"ci"}]}`)
			return
		}
		// A Link header without rel="next" means this is the last page, even
		// though total_count disagrees.
		w.Header().Set("Link", `</x?page=1>; rel="prev"`)
		io.WriteString(w, `{"total_count":99,"workflow_runs":[{"id":2,"name":"ci"}]}`)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	c.MaxPages = 5
	runs, err := c.ListRuns(context.Background(), Repo{Owner: "o", Name: "r"}, RunFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 || atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("runs = %d calls = %d", len(runs), calls)
	}
}
