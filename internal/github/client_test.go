package github

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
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
		// The listing starts with a small warm-up page and only asks for 100
		// per page when it needs more, so the fake must honour per_page to be
		// a faithful server: a page shorter than requested is the last one.
		perPage, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		w.Header().Set("Content-Type", "application/json")
		if page == "1" && perPage == 30 {
			// A full warm-up page: the client must ask for more.
			runs := make([]string, 0, 30)
			for i := 1; i <= 30; i++ {
				runs = append(runs, fmt.Sprintf(
					`{"id":%d,"head_sha":"a%d","head_branch":"main","conclusion":"success","created_at":"2026-01-01T00:00:%02dZ"}`, i, i, i))
			}
			io.WriteString(w, `{"total_count":32,"workflow_runs":[`+strings.Join(runs, ",")+`]}`)
			return
		}
		if page == "2" {
			// The tail: 2 of 32 runs on the second page. A short page ends
			// pagination even though total_count is larger than one page.
			io.WriteString(w, `{"total_count":32,"workflow_runs":[
				{"id":31,"head_sha":"a31","head_branch":"main","conclusion":"success","created_at":"2026-01-02T00:00:31Z"},
				{"id":32,"head_sha":"a32","head_branch":"main","conclusion":"success","created_at":"2026-01-02T00:00:32Z"}]}`)
			return
		}
		io.WriteString(w, `{"total_count":32,"workflow_runs":[]}`)
	}))
	defer srv.Close()

	c := testClient(t, srv.URL)
	runs, err := c.ListRuns(context.Background(), Repo{Owner: "o", Name: "r"}, RunFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 32 {
		t.Fatalf("got %d runs, want 32 (pages %v)", len(runs), pages)
	}
	for i, r := range runs {
		if want := int64(i + 1); r.ID != want {
			t.Fatalf("run %d has id %d, want %d (page order must be preserved)", i, r.ID, want)
		}
	}
	if len(pages) != 2 {
		t.Fatalf("pages = %v, want the warm-up page plus one more", pages)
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
	for _, want := range []string{"branch=main", "event=pull_request", "head_sha=abc123", "per_page=" + strconv.Itoa(warmupPageSize)} {
		if !strings.Contains(gotQuery, want) {
			t.Fatalf("query %q missing %q", gotQuery, want)
		}
	}
}

func TestListJobsPaginationAndAttempt(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		// A full first page so the walk continues, then a short second page
		// that ends it. total_count is deliberately larger than what the pages
		// deliver, which is exactly the condition that would spin forever.
		page := r.URL.Query().Get("page")
		job := func(id int64, name, conclusion string) string {
			return fmt.Sprintf(`{"id":%d,"name":%q,"status":"completed","conclusion":%q}`, id, name, conclusion)
		}
		if page == "1" {
			jobs := make([]string, 0, 100)
			for i := 0; i < 100; i++ {
				jobs = append(jobs, job(int64(1000+i), fmt.Sprintf("p1-%d", i), "success"))
			}
			io.WriteString(w, `{"total_count":101,"jobs":[`+strings.Join(jobs, ",")+`]}`)
			return
		}
		io.WriteString(w, `{"total_count":101,"jobs":[`+job(11, "b", "failure")+`]}`)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	jobs, err := c.ListJobs(context.Background(), Repo{Owner: "o", Name: "r"}, 99, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 101 {
		t.Fatalf("got %d jobs, want 101", len(jobs))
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
		atomic.AddInt32(&calls, 1)
		// The server always sends a full 100-item page but advertises no next
		// page from the second one on, so only Link can stop the client:
		// total_count keeps claiming more, and the pages stay full.
		page := r.URL.Query().Get("page")
		runs := make([]string, 0, 100)
		for i := 0; i < 100; i++ {
			runs = append(runs, fmt.Sprintf(`{"id":%s%03d,"name":"ci"}`, page, i))
		}
		if page == "1" {
			w.Header().Set("Link", `</x?page=3>; rel="next"`)
		} else {
			// A Link header without rel="next" means this is the last page,
			// even though total_count disagrees and the page is full.
			w.Header().Set("Link", `</x?page=1>; rel="prev"`)
		}
		io.WriteString(w, `{"total_count":9999,"workflow_runs":[`+strings.Join(runs, ",")+`]}`)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	c.MaxPages = 5
	runs, err := c.ListRuns(context.Background(), Repo{Owner: "o", Name: "r"}, RunFilter{})
	if err != nil {
		t.Fatal(err)
	}
	// The warm-up page holds 100 runs and the continuation page 100 more; the
	// continuation stops after the first page because Link says so.
	if len(runs) != 200 || atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("runs = %d calls = %d", len(runs), calls)
	}
}

// With no Link header, total_count bounds the page count exactly, so the
// remaining pages are fetched concurrently. The responses must still be
// reassembled in page order.
func TestListRunsParallelPagesKeepOrder(t *testing.T) {
	const total = 230 // 30 on the warm-up page + 200 more, i.e. 3 pages
	var (
		mu       sync.Mutex
		inFlight int
		maxSeen  int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		mu.Lock()
		inFlight++
		if inFlight > maxSeen {
			maxSeen = inFlight
		}
		mu.Unlock()
		// Hold the response briefly so overlapping requests are observable.
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		inFlight--
		mu.Unlock()

		if page == "1" {
			runs := make([]string, 0, 30)
			for i := 1; i <= 30; i++ {
				runs = append(runs, fmt.Sprintf(`{"id":%d,"name":"ci"}`, i))
			}
			io.WriteString(w, fmt.Sprintf(`{"total_count":%d,"workflow_runs":[%s]}`, total, strings.Join(runs, ",")))
			return
		}
		// Pages 2 and 3 hold 100 runs each, in page order.
		p, _ := strconv.Atoi(page)
		first := 30 + (p-2)*100 + 1
		runs := make([]string, 0, 100)
		for i := first; i < first+100; i++ {
			runs = append(runs, fmt.Sprintf(`{"id":%d,"name":"ci"}`, i))
		}
		io.WriteString(w, fmt.Sprintf(`{"total_count":%d,"workflow_runs":[%s]}`, total, strings.Join(runs, ",")))
	}))
	defer srv.Close()

	c := testClient(t, srv.URL)
	c.MaxPages = 10
	runs, err := c.ListRuns(context.Background(), Repo{Owner: "o", Name: "r"}, RunFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != total {
		t.Fatalf("got %d runs, want %d", len(runs), total)
	}
	for i, r := range runs {
		if want := int64(i + 1); r.ID != want {
			t.Fatalf("run %d has id %d, want %d: page order was not preserved", i, r.ID, want)
		}
	}
	if maxSeen < 2 {
		t.Fatalf("max concurrent page requests = %d, want overlapping work", maxSeen)
	}
}

// When neither Link nor total_count is available the walk must still terminate
// on the first short page rather than looping to the page cap.
func TestListRunsWithoutLinkOrTotalCountStops(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		page := r.URL.Query().Get("page")
		if page == "1" {
			runs := make([]string, 0, warmupPageSize)
			for i := 1; i <= warmupPageSize; i++ {
				runs = append(runs, fmt.Sprintf(`{"id":%d,"name":"ci"}`, i))
			}
			io.WriteString(w, `{"workflow_runs":[`+strings.Join(runs, ",")+`]}`)
			return
		}
		io.WriteString(w, `{"workflow_runs":[{"id":999,"name":"ci"}]}`)
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	c.MaxPages = 10
	runs, err := c.ListRuns(context.Background(), Repo{Owner: "o", Name: "r"}, RunFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != warmupPageSize+1 {
		t.Fatalf("got %d runs, want %d", len(runs), warmupPageSize+1)
	}
	if n := atomic.LoadInt32(&calls); n != 2 {
		t.Fatalf("calls = %d, want 2 (the short page must end the walk)", n)
	}
}

// Job pages are fetched concurrently when total_count allows it, and must come
// back in page order with no duplicated or dropped jobs.
func TestListJobsParallelPagesKeepOrder(t *testing.T) {
	const total = 250
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		first := (page-1)*100 + 1
		last := first + 99
		if last > total {
			last = total
		}
		jobs := make([]string, 0, 100)
		for i := first; i <= last; i++ {
			jobs = append(jobs, fmt.Sprintf(`{"id":%d,"name":"job-%d","status":"completed","conclusion":"success"}`, i, i))
		}
		io.WriteString(w, fmt.Sprintf(`{"total_count":%d,"jobs":[%s]}`, total, strings.Join(jobs, ",")))
	}))
	defer srv.Close()

	c := testClient(t, srv.URL)
	c.MaxPages = 10
	jobs, err := c.ListJobs(context.Background(), Repo{Owner: "o", Name: "r"}, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != total {
		t.Fatalf("got %d jobs, want %d", len(jobs), total)
	}
	for i, j := range jobs {
		if want := int64(i + 1); j.ID != want {
			t.Fatalf("job %d has id %d, want %d", i, j.ID, want)
		}
	}
	if n := atomic.LoadInt32(&calls); n != 3 {
		t.Fatalf("calls = %d, want 3 (no speculative pages)", n)
	}
}

// A redirect chain that leaves the API host and returns to it must not
// re-attach the token: comparing only against the first hop would replay the
// original Authorization header on the way back.
func TestRedirectChainDoesNotRestoreToken(t *testing.T) {
	var (
		mu   sync.Mutex
		seen = map[string]string{}
		api  *httptest.Server
		cdn  *httptest.Server
	)
	record := func(name string, r *http.Request) {
		mu.Lock()
		seen[name+": first"] = r.Header.Get("Authorization")
		mu.Unlock()
	}
	api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("api", r)
		// A -> B
		http.Redirect(w, r, cdn.URL+"/blob", http.StatusFound)
	}))
	defer api.Close()
	cdn = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen["cdn: first"] = r.Header.Get("Authorization")
		mu.Unlock()
		// B -> A: back to the API host, but not the original request.
		http.Redirect(w, r, api.URL+"/back", http.StatusFound)
	}))
	defer cdn.Close()

	c := testClient(t, api.URL)
	// The second API request is the callback; give it a body so the call
	// finishes instead of following another hop.
	api.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen["api: back"] = r.Header.Get("Authorization")
		mu.Unlock()
		if r.URL.Path == "/back" {
			io.WriteString(w, "blob-bytes")
			return
		}
		http.Redirect(w, r, cdn.URL+"/blob", http.StatusFound)
	})

	rc, err := c.DownloadJobLog(context.Background(), Repo{Owner: "o", Name: "r"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	rc.Close()
	mu.Lock()
	defer mu.Unlock()
	if got := seen["cdn: first"]; got != "" {
		t.Fatalf("storage host received %q; the token must not cross hosts", got)
	}
	if got := seen["api: back"]; got != "" {
		t.Fatalf("API host received %q on the way back; the token must not be restored", got)
	}
}

func TestGetRunConditionalETag(t *testing.T) {
	var inms []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inms = append(inms, r.Header.Get("If-None-Match"))
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.Header().Set("ETag", `"v1"`)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"v1"`)
		io.WriteString(w, `{"id":42,"attempt":1,"status":"completed","conclusion":"success"}`)
	}))
	defer srv.Close()

	c := testClient(t, srv.URL)
	repo := Repo{Owner: "o", Name: "r"}

	run, tag, notModified, err := c.GetRunConditional(context.Background(), repo, 42, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if notModified || run.ID != 42 {
		t.Fatalf("first fetch: run=%+v notModified=%v", run, notModified)
	}
	if tag != `"v1"` {
		t.Fatalf("etag = %q, want the response validator", tag)
	}

	run, tag, notModified, err = c.GetRunConditional(context.Background(), repo, 42, 1, tag)
	if err != nil {
		t.Fatal(err)
	}
	if !notModified {
		t.Fatal("a matching ETag must report notModified")
	}
	if run.ID != 0 {
		t.Fatalf("notModified returned a run body: %+v", run)
	}
	if tag != `"v1"` {
		t.Fatalf("etag after 304 = %q, want it preserved", tag)
	}
	if len(inms) != 2 || inms[0] != "" || inms[1] != `"v1"` {
		t.Fatalf("If-None-Match values = %q", inms)
	}
}
