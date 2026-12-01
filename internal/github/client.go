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
	"time"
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
			Proxy:                 http.ProxyFromEnvironment,
			ResponseHeaderTimeout: 30 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			ForceAttemptHTTP2:     true,
		},
		// Token stripping on cross-host redirects must be preserved.
		CheckRedirect: checkRedirect,
	}
}

func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("stopped after 10 redirects")
	}
	// Log download URLs redirect to short-lived storage hosts that must not
	// receive the API token.
	if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
		req.Header.Del("Authorization")
	}
	return nil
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
	var lastErr error
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		req, err := c.newRequest(ctx, method, path)
		if err != nil {
			return &Error{Kind: KindBadResponse, Message: err.Error()}
		}
		resp, err := c.httpClient().Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lastErr = &Error{Kind: KindNetwork, Message: c.scrub(err.Error()), Hint: "check connectivity and retry"}
			if attempt >= c.maxRetries() {
				return lastErr
			}
			c.logf("retrying %s after network error (attempt %d)", path, attempt+1)
			if err := c.sleep(ctx, c.backoff(attempt)); err != nil {
				return err
			}
			continue
		}
		// Success: decode straight from the body rather than buffering the whole
		// page first. The byte limit still bounds what is accepted.
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if out == nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<20))
				resp.Body.Close()
				return nil
			}
			decErr := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out)
			resp.Body.Close()
			if decErr != nil {
				return &Error{Kind: KindBadResponse, StatusCode: resp.StatusCode, Message: "invalid JSON: " + decErr.Error()}
			}
			if hdr != nil {
				for k, v := range resp.Header {
					hdr[k] = v
				}
			}
			return nil
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if readErr != nil {
			lastErr = &Error{Kind: KindNetwork, Message: c.scrub(readErr.Error())}
			if attempt >= c.maxRetries() {
				return lastErr
			}
			if err := c.sleep(ctx, c.backoff(attempt)); err != nil {
				return err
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
					return lastErr
				}
				c.logf("rate limited; waiting %s before retry (attempt %d)", wait.Round(time.Millisecond), attempt+1)
				if err := c.sleep(ctx, wait); err != nil {
					return err
				}
				continue
			}
		}
		if resp.StatusCode >= 500 {
			lastErr = c.apiError(resp, body, path)
			if attempt >= c.maxRetries() {
				return lastErr
			}
			c.logf("retrying %s after HTTP %d (attempt %d)", path, resp.StatusCode, attempt+1)
			if err := c.sleep(ctx, c.backoff(attempt)); err != nil {
				return err
			}
			continue
		}
		return c.apiError(resp, body, path)
	}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 120 * time.Second, CheckRedirect: checkRedirect}
}

// downloadClient returns the client used for log bodies. It is created once in
// NewClient so concurrent downloads share a connection pool.
func (c *Client) downloadClient() *http.Client {
	if c.DownloadHTTP != nil {
		return c.DownloadHTTP
	}
	return newDownloadHTTPClient()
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
func (c *Client) ListRuns(ctx context.Context, repo Repo, f RunFilter) ([]Run, error) {
	if err := repo.Validate(); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("per_page", "100")
	if f.Branch != "" {
		q.Set("branch", f.Branch)
	}
	if f.Event != "" {
		q.Set("event", f.Event)
	}
	if f.HeadSHA != "" {
		q.Set("head_sha", f.HeadSHA)
	}
	limit := f.PageLimit
	if limit <= 0 {
		limit = c.maxPages()
	}
	var all []Run
	for page := 1; page <= limit; page++ {
		q.Set("page", strconv.Itoa(page))
		path := c.repoPath(repo) + "/actions/runs?" + q.Encode()
		var pr runsPage
		hdr := make(http.Header)
		if err := c.doJSONHeader(ctx, http.MethodGet, path, &pr, hdr); err != nil {
			return nil, err
		}
		all = append(all, pr.WorkflowRuns...)
		if len(pr.WorkflowRuns) == 0 {
			break
		}
		if next, present := linkRelNext(hdr); present {
			if !next {
				break
			}
		} else if pr.TotalCount > 0 && len(all) >= pr.TotalCount {
			// No Link header (some proxies/GHES): fall back to total_count.
			break
		}
	}
	if f.Workflow != "" {
		filtered := all[:0]
		for _, r := range all {
			if matchesWorkflow(r, f.Workflow) {
				filtered = append(filtered, r)
			}
		}
		all = filtered
	}
	return all, nil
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
	if err := repo.Validate(); err != nil {
		return Run{}, err
	}
	path := fmt.Sprintf("%s/actions/runs/%d", c.repoPath(repo), runID)
	if attempt > 0 {
		path += fmt.Sprintf("/attempts/%d", attempt)
	}
	var r Run
	if err := c.doJSON(ctx, http.MethodGet, path, &r); err != nil {
		return Run{}, err
	}
	if r.Attempt == 0 {
		r.Attempt = 1
	}
	return r, nil
}

// ListJobs returns every job of the given run attempt.
func (c *Client) ListJobs(ctx context.Context, repo Repo, runID int64, attempt int) ([]Job, error) {
	if err := repo.Validate(); err != nil {
		return nil, err
	}
	base := fmt.Sprintf("%s/actions/runs/%d", c.repoPath(repo), runID)
	if attempt > 0 {
		base += fmt.Sprintf("/attempts/%d", attempt)
	}
	var all []Job
	for page := 1; page <= c.maxPages(); page++ {
		path := fmt.Sprintf("%s/jobs?per_page=100&page=%d", base, page)
		var jp jobsPage
		hdr := make(http.Header)
		if err := c.doJSONHeader(ctx, http.MethodGet, path, &jp, hdr); err != nil {
			return nil, err
		}
		all = append(all, jp.Jobs...)
		if len(jp.Jobs) == 0 {
			break
		}
		if next, present := linkRelNext(hdr); present {
			if !next {
				break
			}
		} else if jp.TotalCount > 0 && len(all) >= jp.TotalCount {
			break
		}
	}
	return all, nil
}

// DownloadJobLog requests the job log archive and returns its body stream.
// GitHub answers with a redirect to short-lived storage, which the client
// follows. The caller must close the returned reader.
func (c *Client) DownloadJobLog(ctx context.Context, repo Repo, jobID int64) (io.ReadCloser, error) {
	if err := repo.Validate(); err != nil {
		return nil, err
	}
	path := fmt.Sprintf("%s/actions/jobs/%d/logs", c.repoPath(repo), jobID)
	var lastErr error
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req, err := c.newRequest(ctx, http.MethodGet, path)
		if err != nil {
			return nil, &Error{Kind: KindBadResponse, Message: err.Error()}
		}
		resp, err := c.downloadClient().Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = &Error{Kind: KindNetwork, Message: c.scrub(err.Error()), Hint: "retrieving log for job " + strconv.FormatInt(jobID, 10)}
			if attempt >= c.maxRetries() {
				return nil, lastErr
			}
			if err := c.sleep(ctx, c.backoff(attempt)); err != nil {
				return nil, err
			}
			continue
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp.Body, nil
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
					return nil, lastErr
				}
				if err := c.sleep(ctx, wait); err != nil {
					return nil, err
				}
				continue
			}
		}
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
			return nil, &Error{Kind: KindNotFound, StatusCode: resp.StatusCode, Message: "job log is not available (expired retention or no output)"}
		}
		if resp.StatusCode >= 500 {
			lastErr = c.apiError(resp, body, path)
			if attempt >= c.maxRetries() {
				return nil, lastErr
			}
			if err := c.sleep(ctx, c.backoff(attempt)); err != nil {
				return nil, err
			}
			continue
		}
		return nil, c.apiError(resp, body, path)
	}
}
