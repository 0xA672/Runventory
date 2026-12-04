package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/0xA672/rnv/internal/parallel"
)

// DefaultBaseURL is the public GitHub API endpoint.
const DefaultBaseURL = "https://api.github.com"

// Client is a minimal GitHub REST client. It is safe for concurrent use.
type Client struct {
	BaseURL string
	Token   string
	// HTTP serves JSON API requests. Its whole-exchange timeout is
	// inappropriate for log downloads, which use DownloadHTTP.
	HTTP *http.Client
	// DownloadHTTP serves job log downloads. When nil, a client without a
	// whole-request timeout is used so slow multi-hundred-MB transfers are not
	// aborted mid-stream. Cancellation flows through the request context.
	DownloadHTTP *http.Client
	UserAgent    string
	// MaxRetries bounds retries for retryable failures (network, 5xx, limits).
	MaxRetries int
	// RetryBase is the first backoff delay; it doubles per attempt.
	RetryBase time.Duration
	// MaxWait caps how long a single server-directed wait may be. Reaching the
	// cap is reported as a rate-limit error rather than blocking forever.
	MaxWait time.Duration
	// MaxPages bounds pagination on listing endpoints.
	MaxPages int
	// Logf receives diagnostics; nil discards them.
	Logf func(format string, args ...any)

	// downloadOnce/downloadDefault lazily build the shared download client when
	// DownloadHTTP is nil, so concurrent downloads reuse one connection pool
	// instead of paying a fresh TCP+TLS handshake per log. A Client must not be
	// copied after first use (the once must not be copied).
	downloadOnce    sync.Once
	downloadDefault *http.Client
}

// NewClient returns a client for the given token (possibly empty).
func NewClient(token string) *Client {
	return &Client{
		BaseURL:      DefaultBaseURL,
		Token:        token,
		HTTP:         &http.Client{Timeout: 120 * time.Second, CheckRedirect: checkRedirect},
		DownloadHTTP: newDownloadHTTPClient(),
		UserAgent:    "rnv/0.1",
		MaxRetries:   3,
		RetryBase:    time.Second,
		MaxWait:      30 * time.Second,
		MaxPages:     10,
	}
}

// newDownloadHTTPClient builds the client used for log bodies. It deliberately
// has no whole-request timeout: http.Client.Timeout also bounds reading the
// body, which would abort large or slow log archives. Per-phase timeouts still
// apply, and callers cancel through ctx.
func newDownloadHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			// Hold at least one idle connection per concurrent download so a
			// many-job run reuses connections to the storage host instead of
			// handshaking per log. The default (2) would throttle reuse below the
			// retrieval concurrency.
			MaxIdleConnsPerHost:   parallel.Max,
			ResponseHeaderTimeout: 30 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			ForceAttemptHTTP2:     true,
		},
		// Token stripping on cross-host redirects must be preserved.
		CheckRedirect: checkRedirect,
	}
}

// checkRedirect follows redirects but strips credentials the moment the
// destination differs from the immediately preceding hop.
//
// Comparing with via[0] alone would be wrong: A -> B (stripped) -> A would
// restore the header that http.Client replays from the original request. Only a
// redirect that stayed on the previous host may keep the credential, so a
// chain that leaves the API host and comes back does not re-attach the token.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("stopped after 10 redirects")
	}
	// Log download URLs redirect to short-lived storage hosts that must not
	// receive the API token.
	if len(via) > 0 && !sameOrigin(req.URL, via[len(via)-1].URL) {
		req.Header.Del("Authorization")
	}
	return nil
}

// sameOrigin reports whether two URLs share scheme and host.
func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

func (c *Client) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}

func (c *Client) maxRetries() int {
	if c.MaxRetries < 0 {
		return 0
	}
	return c.MaxRetries
}

func (c *Client) maxPages() int {
	if c.MaxPages <= 0 {
		return 10
	}
	return c.MaxPages
}

func (c *Client) retryBase() time.Duration {
	if c.RetryBase <= 0 {
		return time.Second
	}
	return c.RetryBase
}

func (c *Client) maxWait() time.Duration {
	if c.MaxWait <= 0 {
		return 30 * time.Second
	}
	return c.MaxWait
}

// newRequest builds an API request. path must start with "/".
func (c *Client) newRequest(ctx context.Context, method, path string) (*http.Request, error) {
	base := c.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	ua := c.UserAgent
	if ua == "" {
		ua = "rnv"
	}
	req.Header.Set("User-Agent", ua)
	if c.Token != "" && strings.HasPrefix(req.URL.Path, "/") {
		// Only the API host itself receives the token.
		if host := req.URL.Host; strings.EqualFold(host, hostOf(base)) {
			req.Header.Set("Authorization", "Bearer "+c.Token)
		}
	}
	return req, nil
}

func hostOf(rawBase string) string {
	u, err := url.Parse(rawBase)
	if err != nil {
		return ""
	}
	return u.Host
}

// scrub removes the token from any diagnostic text.
func (c *Client) scrub(s string) string {
	if c.Token == "" {
		return s
	}
	return strings.ReplaceAll(s, c.Token, "[REDACTED]")
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *Client) backoff(attempt int) time.Duration {
	// Bound the shift: on a 64-bit int, 1<<63 is negative and 1<<64 is zero,
	// which would turn a large retry budget into a tight spin loop.
	const maxShift = 10
	if attempt < 0 {
		attempt = 0
	}
	if attempt > maxShift {
		attempt = maxShift
	}
	d := c.retryBase() << uint(attempt)
	if d <= 0 || d > c.maxWait() {
		d = c.maxWait()
	}
	return d
}

// isSecondaryLimit reports whether a 403 body describes GitHub's secondary
// (abuse-detection) rate limit rather than an authorization failure.
func isSecondaryLimit(body []byte) bool {
	s := strings.ToLower(string(body))
	return strings.Contains(s, "secondary rate limit") || strings.Contains(s, "abuse detection")
}

// apiError converts a non-success response into a typed error.
func (c *Client) apiError(resp *http.Response, body []byte, path string) *Error {
	msg := messageFromBody(body, http.StatusText(resp.StatusCode))
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return &Error{Kind: KindAuth, StatusCode: resp.StatusCode, Message: msg, Hint: authHint(c.Token)}
	case resp.StatusCode == http.StatusForbidden:
		// GitHub's secondary rate limits answer 403, often without
		// Retry-After, and are not an authentication problem.
		if isSecondaryLimit(body) {
			return &Error{Kind: KindRateLimit, StatusCode: resp.StatusCode, Message: msg, Hint: "secondary rate limit; back off and retry"}
		}
		return &Error{Kind: KindAuth, StatusCode: resp.StatusCode, Message: msg, Hint: authHint(c.Token)}
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return &Error{Kind: KindNotFound, StatusCode: resp.StatusCode, Message: msg}
	case resp.StatusCode == http.StatusTooManyRequests:
		return &Error{Kind: KindRateLimit, StatusCode: resp.StatusCode, Message: msg, Hint: "wait and retry, or use --refresh later"}
	default:
		return &Error{Kind: KindAPI, StatusCode: resp.StatusCode, Message: c.scrub(msg), Hint: "request " + path + " failed"}
	}
}

// doJSON performs a request and decodes the JSON response into out.
func (c *Client) doJSON(ctx context.Context, method, path string, out any) error {
	return c.doJSONHeader(ctx, method, path, out, nil)
}

// doJSONHeader is doJSON and also copies the final response headers into hdr
// when non-nil. Pagination uses it to read the Link header.
func (c *Client) doJSONHeader(ctx context.Context, method, path string, out any, hdr http.Header) error {
	_, err := c.doJSONConditional(ctx, method, path, out, hdr, "")
	return err
}

// doJSONConditional is doJSONHeader with an optional If-None-Match precondition.
// notModified reports a 304: the caller's cached representation is still current,
// so out is left untouched and the response cost is a few hundred bytes instead
// of the full body.
func (c *Client) doJSONConditional(ctx context.Context, method, path string, out any, hdr http.Header, etag string) (notModified bool, err error) {
	var lastErr error
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		req, err := c.newRequest(ctx, method, path)
		if err != nil {
			return false, &Error{Kind: KindBadResponse, Message: err.Error()}
		}
		if etag != "" && method == http.MethodGet {
			req.Header.Set("If-None-Match", etag)
		}
		resp, err := c.httpClient().Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			lastErr = &Error{Kind: KindNetwork, Message: c.scrub(err.Error()), Hint: "check connectivity and retry"}
			if attempt >= c.maxRetries() {
				return false, lastErr
			}
			c.logf("retrying %s after network error (attempt %d)", path, attempt+1)
			if err := c.sleep(ctx, c.backoff(attempt)); err != nil {
				return false, err
			}
			continue
		}
		copyHeader(hdr, resp.Header)
		if resp.StatusCode == http.StatusNotModified {
			// Drain the whole body: a 304 is tiny by protocol intent, and a
			// partially drained body forces Go to discard the keep-alive
			// connection, costing a reconnect on every later request.
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return true, nil
		}
		// Success: decode straight from the body rather than buffering the whole
		// page first. The byte limit still bounds what is accepted.
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if out == nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<20))
				resp.Body.Close()
				return false, nil
			}
			decErr := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out)
			resp.Body.Close()
			if decErr != nil {
				return false, &Error{Kind: KindBadResponse, StatusCode: resp.StatusCode, Message: "invalid JSON: " + decErr.Error()}
			}
			return false, nil
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if readErr != nil {
			lastErr = &Error{Kind: KindNetwork, Message: c.scrub(readErr.Error())}
			if attempt >= c.maxRetries() {
				return false, lastErr
			}
			if err := c.sleep(ctx, c.backoff(attempt)); err != nil {
				return false, err
			}
			continue
		}
		// Retryable statuses: rate limits and server errors.
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
			wait, limited := rateLimitWait(resp.Header, time.Now())
			if !limited && (resp.StatusCode == http.StatusTooManyRequests || isSecondaryLimit(body)) {
				// A bare 429, or a 403 whose body names a secondary limit,
				// is still a rate limit and worth retrying.
				limited = true
				wait = c.backoff(attempt)
			}
			if limited {
				lastErr = &Error{Kind: KindRateLimit, StatusCode: resp.StatusCode, Message: messageFromBody(body, "rate limit exceeded"), RetryAfter: wait, Hint: "rate limited by GitHub"}
				if attempt >= c.maxRetries() || wait > c.maxWait() {
					return false, lastErr
				}
				c.logf("rate limited; waiting %s before retry (attempt %d)", wait.Round(time.Millisecond), attempt+1)
				if err := c.sleep(ctx, wait); err != nil {
					return false, err
				}
				continue
			}
		}
		if resp.StatusCode >= 500 {
			lastErr = c.apiError(resp, body, path)
			if attempt >= c.maxRetries() {
				return false, lastErr
			}
			c.logf("retrying %s after HTTP %d (attempt %d)", path, resp.StatusCode, attempt+1)
			if err := c.sleep(ctx, c.backoff(attempt)); err != nil {
				return false, err
			}
			continue
		}
		return false, c.apiError(resp, body, path)
	}
}

// copyHeader copies src into dst when dst is non-nil.
func copyHeader(dst, src http.Header) {
	if dst == nil {
		return
	}
	for k, v := range src {
		dst[k] = v
	}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 120 * time.Second, CheckRedirect: checkRedirect}
}

// downloadClient returns the client used for log bodies. NewClient builds it
// once; a Client constructed without DownloadHTTP gets one lazily, under a once,
// so concurrent downloads still share a single connection pool rather than
// constructing a fresh transport (and paying a fresh TCP+TLS handshake) per call.
func (c *Client) downloadClient() *http.Client {
	if c.DownloadHTTP != nil {
		return c.DownloadHTTP
	}
	c.downloadOnce.Do(func() { c.downloadDefault = newDownloadHTTPClient() })
	return c.downloadDefault
}

func (c *Client) repoPath(repo Repo) string {
	return "/repos/" + url.PathEscape(repo.Owner) + "/" + url.PathEscape(repo.Name)
}

// RunFilter narrows workflow run listing. Empty fields are ignored.
type RunFilter struct {
	Branch   string
	Event    string
	HeadSHA  string
	Workflow string // workflow name or file name/path
	// PageLimit overrides the client page cap; 0 = client default.
	PageLimit int
}

// ListRuns returns workflow runs newest first, up to the client's page cap.
//
// Listing runs on every invocation, so it is shaped to minimize round trips
// and never to fetch a page it cannot use:
//
//   - the first page asks for 30 runs (warmupPageSize), which is what a
//     commit- or branch-scoped query needs, so the common case is one request
//     instead of 100 runs of payload;
//   - when the server advertises Link headers they are authoritative, and the
//     remaining pages are walked in order, stopping exactly when the server
//     says there is no next page;
//   - when there is no Link header (proxies, some GHES deployments),
//     total_count bounds the page count exactly, so those pages are fetched
//     concurrently. Concurrency is safe here precisely because the number of
//     pages is known in advance: no speculative request is ever issued.
//
// Server filters (branch, event, head_sha) are passed through so pages are as
// selective as possible.
func (c *Client) ListRuns(ctx context.Context, repo Repo, f RunFilter) ([]Run, error) {
	if err := repo.Validate(); err != nil {
		return nil, err
	}
	base := url.Values{}
	if f.Branch != "" {
		base.Set("branch", f.Branch)
	}
	if f.Event != "" {
		base.Set("event", f.Event)
	}
	if f.HeadSHA != "" {
		base.Set("head_sha", f.HeadSHA)
	}
	limit := f.PageLimit
	if limit <= 0 {
		limit = c.maxPages()
	}
	pagePath := func(page, perPage int) string {
		q := url.Values{}
		for k, v := range base {
			q[k] = v
		}
		q.Set("per_page", strconv.Itoa(perPage))
		q.Set("page", strconv.Itoa(page))
		return c.repoPath(repo) + "/actions/runs?" + q.Encode()
	}

	var pr runsPage
	hdr := make(http.Header)
	if err := c.doJSONHeader(ctx, http.MethodGet, pagePath(1, warmupPageSize), &pr, hdr); err != nil {
		return nil, err
	}
	all := pr.WorkflowRuns
	if len(all) < warmupPageSize {
		// A short page is the last page; this is the whole answer.
		return filterByWorkflow(all, f.Workflow), nil
	}
	if limit < 2 {
		return filterByWorkflow(all, f.Workflow), nil
	}
	// The warm-up page used a smaller per_page, so its page numbers do not line
	// up with the full-size pages that follow: page 2 at per_page=100 starts at
	// item 101, not 31, and items 31-100 would never be fetched. Re-fetch page
	// 1 at the full size and keep only the items past the warm-up window, so
	// every later page aligns with per_page=listPerPage. A server that ignores
	// per_page returns the same warm-up items here, the slice is empty, and the
	// listing stays warm-up-only rather than erroring.
	var full runsPage
	fullHdr := make(http.Header)
	if err := c.doJSONHeader(ctx, http.MethodGet, pagePath(1, listPerPage), &full, fullHdr); err != nil {
		return nil, err
	}
	if n := len(full.WorkflowRuns); n > warmupPageSize {
		all = append(all, full.WorkflowRuns[warmupPageSize:]...)
	}
	if len(full.WorkflowRuns) < listPerPage {
		// The full-size first page is short: this is the whole listing.
		return filterByWorkflow(all, f.Workflow), nil
	}
	// From here on the full-size page's pagination signals are authoritative.
	pr, hdr = full, fullHdr
	if pr.TotalCount > 0 {
		// total_count makes the page count exact, so the remaining pages are
		// fetched concurrently and reassembled by page number. The Link walk is
		// the fallback for a server that does not report total_count.
		pages := pageCount(pr.TotalCount, len(all), limit)
		// Hitting the cap with more runs reported is a silent truncation of the
		// listing; say so, mirroring the inspection package's CapApplied signal,
		// so a user knows to narrow the filter or raise MaxPages.
		if pr.TotalCount > len(all)+(pages-1)*listPerPage {
			c.logf("run listing reached the %d-page cap; the server reports %d runs, more may exist (narrow the filter or raise MaxPages)", limit, pr.TotalCount)
		}
		rest, err := c.listRunsParallel(ctx, pagePath, 2, pages)
		if err != nil {
			return nil, err
		}
		all = append(all, rest...)
	} else if _, hasLink := linkRelNext(hdr); hasLink {
		rest, err := c.listRunsLinked(ctx, pagePath, 2, limit)
		if err != nil {
			return nil, err
		}
		all = append(all, rest...)
	} else {
		// Neither Link nor total_count: walk the pages in order and stop at the
		// first short one, which is the only remaining termination signal.
		rest, err := c.listRunsLinked(ctx, pagePath, 2, limit)
		if err != nil {
			return nil, err
		}
		all = append(all, rest...)
	}
	return filterByWorkflow(all, f.Workflow), nil
}

// warmupPageSize is the first page size for run listing. It matches GitHub's
// own default, which keeps the common one-page case a single small response.
const warmupPageSize = 30

// pageCount returns how many pages in total are needed to cover total items
// once already items have been seen, capped by limit.
func pageCount(total, already, limit int) int {
	if total <= already || total <= 0 {
		return 1
	}
	pages := 1 + (total-already+listPerPage-1)/listPerPage
	if pages > limit {
		pages = limit
	}
	return pages
}

// listPerPage is the page size used for every page after the warm-up page.
const listPerPage = 100

func filterByWorkflow(runs []Run, want string) []Run {
	if want == "" {
		return runs
	}
	filtered := runs[:0]
	for _, r := range runs {
		if matchesWorkflow(r, want) {
			filtered = append(filtered, r)
		}
	}
	return filtered
}

// listRunsLinked walks pages from start to limit in order, following the
// server's Link header. It stops at the first page that is short or that has no
// next link, so it never requests a page the server did not offer.
func (c *Client) listRunsLinked(ctx context.Context, pagePath func(page, perPage int) string, start, limit int) ([]Run, error) {
	var out []Run
	for page := start; page <= limit; page++ {
		var pr runsPage
		hdr := make(http.Header)
		if err := c.doJSONHeader(ctx, http.MethodGet, pagePath(page, listPerPage), &pr, hdr); err != nil {
			return out, err
		}
		out = append(out, pr.WorkflowRuns...)
		if len(pr.WorkflowRuns) < listPerPage {
			break
		}
		if next, present := linkRelNext(hdr); present && !next {
			break
		}
	}
	return out, nil
}

// listRunsParallel fetches pages start..limit concurrently and reassembles them
// in page order. The caller only invokes it when the page count is known from
// total_count, so every request is one the serial path would also have made.
//
// Results are placed by page number, never by arrival order: pages complete out
// of order by definition, and returning them in completion order would silently
// reorder the run list that selection depends on.
func (c *Client) listRunsParallel(ctx context.Context, pagePath func(page, perPage int) string, start, limit int) ([]Run, error) {
	if start > limit {
		return nil, nil
	}
	type pageResult struct {
		page int
		runs []Run
		err  error
	}
	// Buffered so a failing page cannot leave a goroutine blocked forever.
	results := make(chan pageResult, limit-start+1)
	for page := start; page <= limit; page++ {
		page := page
		go func() {
			var pr runsPage
			if err := c.doJSON(ctx, http.MethodGet, pagePath(page, listPerPage), &pr); err != nil {
				results <- pageResult{page: page, err: err}
				return
			}
			results <- pageResult{page: page, runs: pr.WorkflowRuns}
		}()
	}
	byPage := make([][]Run, limit-start+1)
	var firstErr error
	for i := 0; i < limit-start+1; i++ {
		res := <-results
		if res.err != nil {
			if firstErr == nil {
				firstErr = res.err
			}
			continue
		}
		byPage[res.page-start] = res.runs
	}
	if firstErr != nil {
		return nil, firstErr
	}
	var out []Run
	for _, runs := range byPage {
		out = append(out, runs...)
		if len(runs) < listPerPage {
			// Everything after a short page is beyond the end of the listing.
			break
		}
	}
	return out, nil
}

func matchesWorkflow(r Run, want string) bool {
	want = strings.TrimSpace(want)
	if want == "" {
		return true
	}
	if strings.EqualFold(r.Name, want) {
		return true
	}
	if r.Path != "" {
		if strings.EqualFold(r.Path, want) {
			return true
		}
		if strings.EqualFold(pathBase(r.Path), want) {
			return true
		}
	}
	return false
}

func pathBase(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// linkRelNext reports whether the Link header advertises rel="next", and
// whether a Link header was present at all. Callers must distinguish "no next
// page" from "server sent no Link header" so they can fall back to another
// termination signal.
func linkRelNext(hdr http.Header) (next, present bool) {
	link := strings.TrimSpace(hdr.Get("Link"))
	if link == "" {
		return false, false
	}
	for _, part := range strings.Split(link, ",") {
		if strings.Contains(strings.ToLower(part), `rel="next"`) {
			return true, true
		}
	}
	return false, true
}

// GetRun returns run metadata. attempt=0 means the latest attempt.
func (c *Client) GetRun(ctx context.Context, repo Repo, runID int64, attempt int) (Run, error) {
	r, _, _, err := c.GetRunConditional(ctx, repo, runID, attempt, "")
	return r, err
}

// GetRunConditional returns run metadata, sending etag as an If-None-Match
// precondition. notModified reports that the cached ETag still describes the run,
// in which case the returned Run is zero and the caller's copy stays valid. The
// returned etag is the one to store for the next conditional request.
func (c *Client) GetRunConditional(ctx context.Context, repo Repo, runID int64, attempt int, etag string) (Run, string, bool, error) {
	if err := repo.Validate(); err != nil {
		return Run{}, "", false, err
	}
	path := fmt.Sprintf("%s/actions/runs/%d", c.repoPath(repo), runID)
	if attempt > 0 {
		path += fmt.Sprintf("/attempts/%d", attempt)
	}
	var r Run
	hdr := make(http.Header)
	notModified, err := c.doJSONConditional(ctx, http.MethodGet, path, &r, hdr, etag)
	if err != nil {
		return Run{}, "", false, err
	}
	if notModified {
		return Run{}, etag, true, nil
	}
	if r.Attempt == 0 {
		r.Attempt = 1
	}
	return r, strings.TrimSpace(hdr.Get("ETag")), false, nil
}

// ListJobs returns every job of the given run attempt.
//
// A run's jobs are bounded (GitHub caps a matrix at 256 jobs) and the caller
// always needs all of them, so the first page is already the maximum size. The
// page count is then known exactly from total_count and the remaining pages are
// fetched concurrently: no speculative request, and pagination latency is the
// slowest page rather than the sum of pages.
func (c *Client) ListJobs(ctx context.Context, repo Repo, runID int64, attempt int) ([]Job, error) {
	if err := repo.Validate(); err != nil {
		return nil, err
	}
	base := fmt.Sprintf("%s/actions/runs/%d", c.repoPath(repo), runID)
	if attempt > 0 {
		base += fmt.Sprintf("/attempts/%d", attempt)
	}
	pagePath := func(page int) string {
		return fmt.Sprintf("%s/jobs?per_page=%d&page=%d", base, listPerPage, page)
	}
	limit := c.maxPages()

	var jp jobsPage
	hdr := make(http.Header)
	if err := c.doJSONHeader(ctx, http.MethodGet, pagePath(1), &jp, hdr); err != nil {
		return nil, err
	}
	all := jp.Jobs
	if len(all) < listPerPage {
		return all, nil
	}

	if next, present := linkRelNext(hdr); present && !next {
		return all, nil
	}
	pages := pageCount(jp.TotalCount, len(all), limit)
	if jp.TotalCount > len(all)+(pages-1)*listPerPage {
		c.logf("job listing reached the %d-page cap; the server reports %d jobs, more may exist (raise MaxPages)", limit, jp.TotalCount)
	}
	if pages > 1 {
		rest, err := c.listJobsParallel(ctx, pagePath, 2, pages)
		if err != nil {
			return nil, err
		}
		all = append(all, rest...)
		return all, nil
	}
	// No usable total_count: fall back to walking pages in order.
	for page := 2; page <= limit; page++ {
		var next jobsPage
		hdr := make(http.Header)
		if err := c.doJSONHeader(ctx, http.MethodGet, pagePath(page), &next, hdr); err != nil {
			return nil, err
		}
		all = append(all, next.Jobs...)
		if len(next.Jobs) < listPerPage {
			break
		}
		if n, present := linkRelNext(hdr); present && !n {
			break
		}
	}
	return all, nil
}

// listJobsParallel fetches job pages start..limit concurrently and reassembles
// them in page order. The caller invokes it only when total_count makes the page
// count exact, so no speculative request is issued.
//
// Pages complete out of order, so results are placed by page number rather than
// by arrival order: job order is part of the report.
func (c *Client) listJobsParallel(ctx context.Context, pagePath func(int) string, start, limit int) ([]Job, error) {
	if start > limit {
		return nil, nil
	}
	type pageResult struct {
		page int
		jobs []Job
		err  error
	}
	// Buffered so a failing page cannot leave a goroutine blocked forever.
	results := make(chan pageResult, limit-start+1)
	for page := start; page <= limit; page++ {
		page := page
		go func() {
			var jp jobsPage
			if err := c.doJSON(ctx, http.MethodGet, pagePath(page), &jp); err != nil {
				results <- pageResult{page: page, err: err}
				return
			}
			results <- pageResult{page: page, jobs: jp.Jobs}
		}()
	}
	byPage := make([][]Job, limit-start+1)
	var firstErr error
	for i := 0; i < limit-start+1; i++ {
		res := <-results
		if res.err != nil {
			if firstErr == nil {
				firstErr = res.err
			}
			continue
		}
		byPage[res.page-start] = res.jobs
	}
	if firstErr != nil {
		return nil, firstErr
	}
	var out []Job
	for _, jobs := range byPage {
		out = append(out, jobs...)
		if len(jobs) < listPerPage {
			// Everything after a short page is beyond the end of the listing.
			break
		}
	}
	return out, nil
}

// DownloadJobLog requests the job log archive and returns its body stream.
// GitHub answers with a redirect to short-lived storage, which the client
// follows. The caller must close the returned reader.
func (c *Client) DownloadJobLog(ctx context.Context, repo Repo, jobID int64) (io.ReadCloser, error) {
	body, _, _, err := c.DownloadJobLogConditional(ctx, repo, jobID, "")
	return body, err
}

// DownloadJobLogConditional is DownloadJobLog with an optional If-None-Match
// precondition. A finished job's log never changes, so a validator makes a
// re-check cost a few hundred bytes instead of the whole archive: a partial
// log that is still being written, or an unchanged one, answers 304 and the
// cached bytes stay current.
//
// notModified reports the 304, in which case body is nil. validator is the
// response's ETag, empty when the server offered none.
func (c *Client) DownloadJobLogConditional(ctx context.Context, repo Repo, jobID int64, etag string) (io.ReadCloser, string, bool, error) {
	if err := repo.Validate(); err != nil {
		return nil, "", false, err
	}
	path := fmt.Sprintf("%s/actions/jobs/%d/logs", c.repoPath(repo), jobID)
	var lastErr error
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, "", false, err
		}
		req, err := c.newRequest(ctx, http.MethodGet, path)
		if err != nil {
			return nil, "", false, &Error{Kind: KindBadResponse, Message: err.Error()}
		}
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		resp, err := c.downloadClient().Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, "", false, ctx.Err()
			}
			lastErr = &Error{Kind: KindNetwork, Message: c.scrub(err.Error()), Hint: "retrieving log for job " + strconv.FormatInt(jobID, 10)}
			if attempt >= c.maxRetries() {
				return nil, "", false, lastErr
			}
			if err := c.sleep(ctx, c.backoff(attempt)); err != nil {
				return nil, "", false, err
			}
			continue
		}
		if resp.StatusCode == http.StatusNotModified && etag != "" {
			resp.Body.Close()
			return nil, etag, true, nil
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp.Body, resp.Header.Get("ETag"), false, nil
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
			wait, limited := rateLimitWait(resp.Header, time.Now())
			if !limited && (resp.StatusCode == http.StatusTooManyRequests || isSecondaryLimit(body)) {
				limited = true
				wait = c.backoff(attempt)
			}
			if limited {
				lastErr = &Error{Kind: KindRateLimit, StatusCode: resp.StatusCode, Message: messageFromBody(body, "rate limit exceeded"), RetryAfter: wait}
				if attempt >= c.maxRetries() || wait > c.maxWait() {
					return nil, "", false, lastErr
				}
				if err := c.sleep(ctx, wait); err != nil {
					return nil, "", false, err
				}
				continue
			}
		}
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
			return nil, "", false, &Error{Kind: KindNotFound, StatusCode: resp.StatusCode, Message: "job log is not available (expired retention or no output)"}
		}
		if resp.StatusCode >= 500 {
			lastErr = c.apiError(resp, body, path)
			if attempt >= c.maxRetries() {
				return nil, "", false, lastErr
			}
			if err := c.sleep(ctx, c.backoff(attempt)); err != nil {
				return nil, "", false, err
			}
			continue
		}
		return nil, "", false, c.apiError(resp, body, path)
	}
}
