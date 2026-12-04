package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0xA672/rnv/internal/discovery"
	"github.com/0xA672/rnv/internal/github"
	"github.com/0xA672/rnv/internal/inspection"
	"github.com/0xA672/rnv/internal/retrieval"
)

// ghServer is a fake GitHub Actions API. It paginates the way GitHub does:
// page and per_page are honoured (per_page defaults to 30 and is capped at
// 100), total_count is the unpaginated total, and a Link header with
// rel="next" is sent while pages remain. A fake that ignored those parameters
// would let a pagination bug pass every test that goes through the CLI.
type ghServer struct {
	mu           sync.Mutex
	runs         []github.Run
	jobs         []github.Job
	logs         map[int64]string
	missingLogs  map[int64]bool
	unauthorized bool
	// seen records the request URI of every call, in order.
	seen []string
}

// pageWindow returns the slice bounds GitHub would return for the request's
// page and per_page, along with the page size and page number it used. A page
// past the end is empty rather than an error.
func pageWindow(r *http.Request, n int) (start, end, per, page int) {
	per = 30
	if v, err := strconv.Atoi(r.URL.Query().Get("per_page")); err == nil && v > 0 {
		per = v
	}
	if per > 100 {
		per = 100
	}
	page = 1
	if v, err := strconv.Atoi(r.URL.Query().Get("page")); err == nil && v > 0 {
		page = v
	}
	if page-1 > n/per {
		// Past the last page; keep the arithmetic away from overflow.
		return n, n, per, page
	}
	start = (page - 1) * per
	if end = start + per; end > n {
		end = n
	}
	return start, end, per, page
}

// linkHeader builds the Link header GitHub sends while more pages remain.
func linkHeader(r *http.Request, page, per, total int) string {
	if per <= 0 || page > total/per {
		return ""
	}
	pageURL := func(p int) string {
		u := *r.URL
		q := u.Query()
		q.Set("page", strconv.Itoa(p))
		q.Set("per_page", strconv.Itoa(per))
		u.RawQuery = q.Encode()
		u.Scheme = "https"
		u.Host = r.Host
		return u.String()
	}
	last := (total + per - 1) / per
	return fmt.Sprintf(`<%s>; rel="next", <%s>; rel="last"`, pageURL(page+1), pageURL(last))
}

func (g *ghServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.unauthorized {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"message":"Bad credentials"}`)
		return
	}
	path := r.URL.Path
	g.seen = append(g.seen, r.URL.RequestURI())
	writeJSON := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	switch {
	case strings.HasSuffix(path, "/actions/runs"):
		start, end, per, page := pageWindow(r, len(g.runs))
		if link := linkHeader(r, page, per, len(g.runs)); link != "" {
			w.Header().Set("Link", link)
		}
		writeJSON(map[string]any{"total_count": len(g.runs), "workflow_runs": g.runs[start:end]})
	case strings.HasSuffix(path, "/jobs"):
		start, end, per, page := pageWindow(r, len(g.jobs))
		if link := linkHeader(r, page, per, len(g.jobs)); link != "" {
			w.Header().Set("Link", link)
		}
		writeJSON(map[string]any{"total_count": len(g.jobs), "jobs": g.jobs[start:end]})
	case strings.Contains(path, "/actions/jobs/") && strings.HasSuffix(path, "/logs"):
		id := idBeforeLogs(path)
		if g.missingLogs[id] {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"Not Found"}`)
			return
		}
		io.WriteString(w, g.logs[id])
	case strings.HasPrefix(path, "/repos/") && strings.Contains(path, "/actions/runs/"):
		id := lastNumericSegment(path)
		for _, run := range g.runs {
			if run.ID == id {
				writeJSON(run)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"message":"Not Found"}`)
	default:
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"message":"Not Found"}`)
	}
}

func idBeforeLogs(path string) int64 {
	parts := strings.Split(strings.TrimSuffix(path, "/logs"), "/")
	id, _ := strconv.ParseInt(parts[len(parts)-1], 10, 64)
	return id
}

func lastNumericSegment(path string) int64 {
	parts := strings.Split(strings.TrimSuffix(path, "/"), "/")
	id, _ := strconv.ParseInt(parts[len(parts)-1], 10, 64)
	return id
}

func newGHServer() *ghServer {
	created := func(day int) time.Time { return time.Date(2026, 1, day, 10, 0, 0, 0, time.UTC) }
	return &ghServer{
		runs: []github.Run{
			{
				ID: 100, RunNumber: 100, Attempt: 1, WorkflowID: 9, Name: "CI",
				Path: ".github/workflows/ci.yml", HeadSHA: "abcdef1234567890",
				HeadBranch: "main", Event: "push", Status: "completed",
				Conclusion: "success", CreatedAt: created(1),
			},
			{
				ID: 101, RunNumber: 101, Attempt: 1, WorkflowID: 9, Name: "CI",
				Path: ".github/workflows/ci.yml", HeadSHA: "abcdef1234567890",
				HeadBranch: "main", Event: "push", Status: "completed",
				Conclusion: "failure", CreatedAt: created(2),
			},
		},
		jobs: []github.Job{
			{ID: 1, Name: "test-linux", Status: "completed", Conclusion: "success"},
			{ID: 2, Name: "test-windows", Status: "completed", Conclusion: "failure",
				Steps: []github.Step{
					{Number: 1, Name: "Set up job", Status: "completed", Conclusion: "success"},
					{Number: 2, Name: "Run tests", Status: "completed", Conclusion: "failure"},
				}},
			{ID: 3, Name: "deploy", Status: "completed", Conclusion: "skipped"},
		},
		logs: map[int64]string{
			1: "linux ok\nall tests passed\n",
			2: "step 1\nsome error: boom\nstep 3\n",
			3: "",
		},
		missingLogs: map[int64]bool{},
	}
}

func fakeGitRunner(t *testing.T) func(context.Context, string, ...string) (string, error) {
	t.Helper()
	return func(_ context.Context, _ string, args ...string) (string, error) {
		switch strings.Join(args, " ") {
		case "remote -v":
			return "origin\thttps://github.com/owner/repo.git (fetch)\norigin\thttps://github.com/owner/repo.git (push)\n", nil
		case "rev-parse --abbrev-ref HEAD":
			return "main\n", nil
		case "rev-parse HEAD":
			return "abcdef1234567890\n", nil
		}
		if strings.HasPrefix(strings.Join(args, " "), "rev-parse --verify") {
			return "abcdef1234567890\n", nil
		}
		return "", errors.New("unexpected git call: " + strings.Join(args, " "))
	}
}

type testEnv struct {
	t        *testing.T
	gh       *ghServer
	srv      *httptest.Server
	cacheDir string
	workDir  string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	gh := newGHServer()
	srv := httptest.NewServer(gh)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	return &testEnv{t: t, gh: gh, srv: srv, cacheDir: filepath.Join(dir, "cache"), workDir: dir}
}

// run executes rnv with the base flags and returns exit code, stdout, stderr.
func (e *testEnv) run(args ...string) (int, string, string) {
	e.t.Helper()
	full := append([]string{"--base-url", e.srv.URL, "--cache-dir", e.cacheDir, "--no-color"}, args...)
	var out, errOut bytes.Buffer
	app := New(&out, &errOut)
	app.Getwd = func() (string, error) { return e.workDir, nil }
	app.GitRunner = fakeGitRunner(e.t)
	app.IsTerminal = func(io.Writer) bool { return false }
	app.Now = func() time.Time { return time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC) }
	app.TokenRunner = func(context.Context, string, ...string) (string, error) {
		return "", errors.New("gh unavailable")
	}
	code := app.RunContext(context.Background(), full)
	return code, out.String(), errOut.String()
}

func TestShowDefault(t *testing.T) {
	e := newTestEnv(t)
	code, out, errOut := e.run()
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	for _, want := range []string{
		"Runventory", "Repository:", "owner/repo", "Workflow:", "CI",
		"FAIL", "test-windows", "Run tests", "3 / 3 available jobs retrieved",
		"rnv logs --failed", "rnv export",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in output:\n%s\nstderr:\n%s", want, out, errOut)
		}
	}
	// Default run selection picks the most recent run (101, failure).
	if !strings.Contains(out, "#101") {
		t.Fatalf("expected run #101 in:\n%s", out)
	}
	if strings.Contains(errOut, "incomplete") {
		t.Fatalf("unexpected incomplete retrieval: %s", errOut)
	}
}

func TestShowJSON(t *testing.T) {
	e := newTestEnv(t)
	code, out, errOut := e.run("--format", "json")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	var doc struct {
		SchemaVersion int    `json:"schema_version"`
		Repository    string `json:"repository"`
		RunID         int64  `json:"run_id"`
		Attempt       int    `json:"attempt"`
		Retrieval     struct {
			Status string `json:"status"`
		} `json:"retrieval"`
		Jobs []struct {
			Name      string `json:"name"`
			LogStatus string `json:"log_status"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if doc.SchemaVersion != 1 || doc.Repository != "owner/repo" || doc.RunID != 101 {
		t.Fatalf("doc = %#v", doc)
	}
	if doc.Retrieval.Status != "complete" || len(doc.Jobs) != 3 {
		t.Fatalf("retrieval = %#v jobs = %d", doc.Retrieval, len(doc.Jobs))
	}
}

func TestShowLLM(t *testing.T) {
	e := newTestEnv(t)
	code, out, errOut := e.run("--format", "llm")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	for _, want := range []string{"# CI run evidence", "## Identity", "## Conclusion", "## Retrieval completeness", "source:"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

func TestLogsFailedOnly(t *testing.T) {
	e := newTestEnv(t)
	code, out, errOut := e.run("logs", "--failed")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(out, "error: boom") {
		t.Fatalf("failed log content missing:\n%s", out)
	}
	if strings.Contains(out, "linux ok") {
		t.Fatalf("passing job log leaked into --failed output:\n%s", out)
	}
}

func TestLogsGrepWithContext(t *testing.T) {
	e := newTestEnv(t)
	code, out, errOut := e.run("logs", "--grep", "error", "--context", "1")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	for _, want := range []string{"test-windows:2: some error: boom", "test-windows:1- step 1", "test-windows:3- step 3"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

func TestExportDirectory(t *testing.T) {
	e := newTestEnv(t)
	target := filepath.Join(e.workDir, "ci-report")
	code, out, errOut := e.run("export", "-o", target)
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(out, "Exported 3 job logs") {
		t.Fatalf("summary missing:\n%s", out)
	}
	for _, name := range []string{"summary.md", "metadata.json", "full.log", "jobs/test-linux.log", "jobs/test-windows.log", "jobs/deploy.log"} {
		if _, err := os.Stat(filepath.Join(target, filepath.FromSlash(name))); err != nil {
			t.Fatalf("missing %s: %v", name, err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(target, "jobs", "test-windows.log"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != e.gh.logs[2] {
		t.Fatalf("log not preserved verbatim: %q", raw)
	}
	meta, err := os.ReadFile(filepath.Join(target, "metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(meta), `"log_file": "jobs/test-windows.log"`) {
		t.Fatalf("metadata missing log_file:\n%s", meta)
	}
	// Re-exporting without --force must be refused.
	code, _, errOut = e.run("export", "-o", target)
	if code != ExitFailure || !strings.Contains(errOut, "already exists") {
		t.Fatalf("expected refusal, code=%d stderr=%s", code, errOut)
	}
	code, _, errOut = e.run("export", "-o", target, "--force")
	if code != ExitOK {
		t.Fatalf("force export failed: %d %s", code, errOut)
	}
}

func TestExportFailedOnly(t *testing.T) {
	e := newTestEnv(t)
	target := filepath.Join(e.workDir, "failure-report")
	code, _, errOut := e.run("export", "--failed", "-o", target)
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	entries, err := os.ReadDir(filepath.Join(target, "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "test-windows.log" {
		t.Fatalf("jobs dir = %#v", entries)
	}
}

func TestExportSingleJobFile(t *testing.T) {
	e := newTestEnv(t)
	target := filepath.Join(e.workDir, "windows.log")
	code, _, errOut := e.run("export", "--job", "test-windows", "-o", target)
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != e.gh.logs[2] {
		t.Fatalf("single job export = %q", data)
	}
}

// The llm format owns stdout: the report is the whole payload and the one-line
// file summary belongs on stderr. The summary branch used to fall through and
// append "Exported ..." to the report, for directory and single-job exports
// alike.
func TestExportLLMFormatKeepsReportOnly(t *testing.T) {
	cases := []struct {
		name string
		args func(dir string) []string
	}{
		{"directory", func(dir string) []string {
			return []string{"export", "-o", filepath.Join(dir, "ci-report")}
		}},
		{"single-job", func(dir string) []string {
			return []string{"export", "--job", "test-windows", "-o", filepath.Join(dir, "windows.log")}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			args := append(tc.args(e.workDir), "--format", "llm")
			code, out, errOut := e.run(args...)
			if code != ExitOK {
				t.Fatalf("exit = %d, stderr = %s", code, errOut)
			}
			if !strings.Contains(out, "# CI run evidence") {
				t.Fatalf("stdout is not the llm report:\n%s", out)
			}
			if strings.Contains(out, "Exported") {
				t.Fatalf("human summary leaked onto the report stream:\n%s", out)
			}
			if !strings.Contains(errOut, "wrote") {
				t.Fatalf("file summary missing from stderr: %s", errOut)
			}
		})
	}
}

func TestExportLogTargetRequiresOneJob(t *testing.T) {
	e := newTestEnv(t)
	target := filepath.Join(e.workDir, "out.log")
	code, _, errOut := e.run("export", "-o", target)
	if code != ExitUsage {
		t.Fatalf("exit = %d, want %d (stderr: %s)", code, ExitUsage, errOut)
	}
	if _, err := os.Stat(target); err == nil {
		t.Fatalf("a filesystem entry named out.log was created")
	}
}

// Scanning jobs concurrently must not reorder or alter the output: emission is
// ordered after collection.
func TestParallelGrepOutputMatchesSerial(t *testing.T) {
	e := newTestEnv(t)
	e.gh.logs[1] = "error one\nok\n"
	e.gh.logs[3] = "ok\nerror two\n"

	code, serial, errOut := e.run("logs", "--grep", "error", "--limit", "5", "--concurrency", "1")
	if code != ExitOK {
		t.Fatalf("serial exit = %d, stderr = %s", code, errOut)
	}
	code, parallel, errOut := e.run("logs", "--grep", "error", "--limit", "5", "--concurrency", "3")
	if code != ExitOK {
		t.Fatalf("parallel exit = %d, stderr = %s", code, errOut)
	}
	if serial != parallel {
		t.Fatalf("parallel output differs from serial:\n--- serial ---\n%s\n--- parallel ---\n%s", serial, parallel)
	}
	for _, want := range []string{"error one", "error two", "===== job:"} {
		if !strings.Contains(serial, want) {
			t.Fatalf("missing %q in:\n%s", want, serial)
		}
	}
}

// Without --limit the grep path streams each job through a bounded pipe into an
// ordered drain. The output must not depend on how many scanners run at once.
func TestStreamingGrepOutputMatchesSerial(t *testing.T) {
	e := newTestEnv(t)
	e.gh.logs[1] = "error one\nok\nerror two\n"
	e.gh.logs[3] = "ok\nerror three\n"

	code, one, errOut := e.run("logs", "--grep", "error", "--concurrency", "1")
	if code != ExitOK {
		t.Fatalf("one worker exit = %d, stderr = %s", code, errOut)
	}
	code, many, errOut := e.run("logs", "--grep", "error", "--concurrency", "3")
	if code != ExitOK {
		t.Fatalf("three workers exit = %d, stderr = %s", code, errOut)
	}
	if one != many {
		t.Fatalf("concurrent streaming output differs:\n--- one ---\n%s\n--- many ---\n%s", one, many)
	}
	for _, want := range []string{"error one", "error two", "error three", "===== job:"} {
		if !strings.Contains(one, want) {
			t.Fatalf("missing %q in:\n%s", want, one)
		}
	}
}

func TestIncompleteRetrievalExitCode(t *testing.T) {
	e := newTestEnv(t)
	e.gh.missingLogs[2] = true
	code, out, errOut := e.run()
	if code != ExitIncomplete {
		t.Fatalf("exit = %d, want %d (stderr %s)", code, ExitIncomplete, errOut)
	}
	if !strings.Contains(errOut, "incomplete retrieval") {
		t.Fatalf("stderr = %s", errOut)
	}
	if !strings.Contains(out, "test-windows") {
		t.Fatalf("summary missing job: %s", out)
	}
}

func TestCheckModeExitCode(t *testing.T) {
	e := newTestEnv(t)
	code, _, errOut := e.run("--check")
	if code != ExitFailure {
		t.Fatalf("exit = %d, want %d (stderr %s)", code, ExitFailure, errOut)
	}
	if !strings.Contains(errOut, "--check") {
		t.Fatalf("stderr = %s", errOut)
	}
}

func TestCheckModeSuccess(t *testing.T) {
	e := newTestEnv(t)
	e.gh.runs = e.gh.runs[:1] // only the successful run
	code, _, errOut := e.run("100", "--check")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
}

func TestAuthFailureExitCode(t *testing.T) {
	e := newTestEnv(t)
	e.gh.unauthorized = true
	code, _, errOut := e.run()
	if code != ExitAuth {
		t.Fatalf("exit = %d, want %d (stderr %s)", code, ExitAuth, errOut)
	}
	if !strings.Contains(errOut, "authentication") {
		t.Fatalf("stderr = %s", errOut)
	}
}

func TestUsageErrors(t *testing.T) {
	e := newTestEnv(t)
	cases := [][]string{
		{"--bogus"},
		{"job"},
		{"--format", "xml"},
		{"--context", "-1"},
		{"cache", "bogus"},
		{"logs", "unexpected"},
		// Command-specific flags given to a command that cannot use them.
		{"jobs", "--grep", "error"},
		{"show", "--limit", "2"},
		// show builds one report for the whole run, so --job would be ignored.
		{"show", "--job", "build"},
		{"export", "--stdout"},
		{"export", "--no-logs"},
		{"logs", "--out", "x"},
		{"cache", "--force"},
		// An attached empty value used to clear the setting, and normalize then
		// filled in a default: the user asked for one path and got another.
		{"export", "-o="},
		{"--out="},
		// An empty pattern would silently select raw-log output instead of a
		// search, which is a different mode rather than "match every line".
		{"logs", "--grep="},
		{"logs", "--grep", ""},
		// --context sizes a per-match ring, so it is bounded rather than unbounded.
		{"logs", "--context", "1001"},
	}
	for _, args := range cases {
		code, _, errOut := e.run(args...)
		if code != ExitUsage {
			t.Fatalf("%v: exit = %d, want %d (stderr %s)", args, code, ExitUsage, errOut)
		}
	}
}

// Without a token the API allows 60 requests an hour, which otherwise surfaces
// as a rate-limit (network) failure; the real cause must be stated.
func TestUnauthenticatedRunWarns(t *testing.T) {
	e := newTestEnv(t)
	code, _, errOut := e.run()
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(errOut, "no GitHub token") {
		t.Fatalf("missing unauthenticated warning: %s", errOut)
	}
}

// A cache hit must say how old the metadata is, so --refresh is an informed
// choice rather than a guess.
func TestCachedMetadataAgeIsReported(t *testing.T) {
	e := newTestEnv(t)
	if code, _, errOut := e.run(); code != ExitOK {
		t.Fatalf("first run: %d %s", code, errOut)
	}
	code, _, errOut := e.run()
	if code != ExitOK {
		t.Fatalf("second run: %d %s", code, errOut)
	}
	if !strings.Contains(errOut, "job metadata cached") || !strings.Contains(errOut, "--refresh") {
		t.Fatalf("missing cache-age notice: %s", errOut)
	}
}

func TestJobsCommand(t *testing.T) {
	e := newTestEnv(t)
	code, out, errOut := e.run("jobs")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	for _, want := range []string{"Run #101", "test-linux", "test-windows", "failed steps: Run tests", "1 passed, 1 failed, 0 cancelled, 1 skipped, 0 other"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

func TestJobsJSON(t *testing.T) {
	e := newTestEnv(t)
	code, out, errOut := e.run("jobs", "--format", "json")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	var jobs []map[string]any
	if err := json.Unmarshal([]byte(out), &jobs); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if len(jobs) != 3 {
		t.Fatalf("jobs = %d", len(jobs))
	}
}

func TestJobCommand(t *testing.T) {
	e := newTestEnv(t)
	code, out, errOut := e.run("job", "test-windows")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	for _, want := range []string{"Job: test-windows", "Steps", "Run tests", "Findings", "Log tail"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

func TestUnknownJobExitCode(t *testing.T) {
	e := newTestEnv(t)
	code, _, errOut := e.run("job", "nope")
	if code != ExitUnavailable {
		t.Fatalf("exit = %d, want %d (stderr %s)", code, ExitUnavailable, errOut)
	}
	if !strings.Contains(errOut, "available jobs") {
		t.Fatalf("stderr = %s", errOut)
	}
}

// The default view picks the most recent run. With more runs than fit on one
// page, that run is on the last page, so this fails if the client loses or
// duplicates any page on the way there — the end-to-end guard for pagination.
func TestRunListPaginates(t *testing.T) {
	e := newTestEnv(t)
	created := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	const total = 230
	runs := make([]github.Run, 0, total)
	for i := 1; i <= total; i++ {
		runs = append(runs, github.Run{
			ID: int64(1000 + i), RunNumber: int64(i), Attempt: 1, WorkflowID: 9, Name: "CI",
			Path: ".github/workflows/ci.yml", HeadSHA: "abcdef1234567890",
			HeadBranch: "main", Event: "push", Status: "completed",
			Conclusion: "failure", CreatedAt: created.Add(time.Duration(i) * time.Hour),
		})
	}
	// One run in the middle of the listing belongs to another workflow, so the
	// CLI can be asked for it by name: it is the 57th run, which is past the
	// small first page but still on the first full-size page. A client that
	// kept the warm-up page and then jumped to page 2 would never see it.
	runs[56].Name = "Nightly"
	runs[56].Path = ".github/workflows/nightly.yml"
	e.gh.runs = runs

	code, out, errOut := e.run("--format", "json")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(out, `"run_id": 1230`) {
		t.Fatalf("expected the newest run 1230 in:\n%s", out)
	}
	code, out, errOut = e.run("--workflow", "nightly", "--format", "json")
	if code != ExitOK {
		t.Fatalf("nightly: exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(out, `"run_id": 1057`) {
		t.Fatalf("expected run 1057 from the middle of the listing in:\n%s", out)
	}
	// The fake honours per_page, so the client must have walked all three
	// full-size pages: a warm-up page, then page 1 again at per_page=100, then
	// pages 2 and 3.
	e.gh.mu.Lock()
	seen := append([]string(nil), e.gh.seen...)
	e.gh.mu.Unlock()
	var fullPages []string
	for _, uri := range seen {
		if strings.Contains(uri, "/actions/runs") && strings.Contains(uri, "per_page=100") {
			fullPages = append(fullPages, uri)
		}
	}
	for _, want := range []string{"page=1", "page=2", "page=3"} {
		found := false
		for _, uri := range fullPages {
			if strings.Contains(uri, want) {
				found = true
			}
		}
		if !found {
			t.Fatalf("no full-size request for %s; run requests were %v", want, seen)
		}
	}
}

func TestNoRunsExitCode(t *testing.T) {
	e := newTestEnv(t)
	e.gh.runs = nil
	code, _, errOut := e.run()
	if code != ExitUnavailable {
		t.Fatalf("exit = %d, want %d (stderr %s)", code, ExitUnavailable, errOut)
	}
	if !strings.Contains(errOut, "no workflow run") {
		t.Fatalf("stderr = %s", errOut)
	}
}

func TestExplicitRunID(t *testing.T) {
	e := newTestEnv(t)
	code, out, errOut := e.run("100", "--format", "json")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(out, `"run_id": 100`) {
		t.Fatalf("expected run 100 in:\n%s", out)
	}
}

func TestCacheInfoAndClear(t *testing.T) {
	e := newTestEnv(t)
	if code, _, errOut := e.run(); code != ExitOK {
		t.Fatalf("warm-up run failed: %d %s", code, errOut)
	}
	code, out, errOut := e.run("cache", "info")
	if code != ExitOK {
		t.Fatalf("cache info exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(out, "cache:") || !strings.Contains(out, "runs:") {
		t.Fatalf("cache info output:\n%s", out)
	}
	code, out, errOut = e.run("cache", "clear")
	if code != ExitOK || !strings.Contains(out, "cleared cache") {
		t.Fatalf("cache clear: %d %q %s", code, out, errOut)
	}
}

func TestCachePrune(t *testing.T) {
	e := newTestEnv(t)
	if code, _, errOut := e.run(); code != ExitOK {
		t.Fatalf("warm-up run failed: %d %s", code, errOut)
	}
	code, out, errOut := e.run("cache", "prune", "--max-age", "1h")
	if code != ExitOK {
		t.Fatalf("cache prune exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(out, "pruned cache") || !strings.Contains(out, "runs:") {
		t.Fatalf("cache prune output:\n%s", out)
	}
	// A generous bound must leave the warm cache in place.
	code, out, errOut = e.run("cache", "prune", "--max-size", "1000000000")
	if code != ExitOK {
		t.Fatalf("cache prune exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(out, "runs:    0 removed") {
		t.Fatalf("a large bound evicted entries:\n%s", out)
	}
	// The bounds belong to prune only.
	if code, _, _ := e.run("cache", "info", "--max-size", "10"); code != ExitUsage {
		t.Fatalf("cache info --max-size exit = %d, want %d", code, ExitUsage)
	}
}

func TestSecondRunUsesCache(t *testing.T) {
	e := newTestEnv(t)
	if code, _, errOut := e.run(); code != ExitOK {
		t.Fatalf("first run failed: %d %s", code, errOut)
	}
	e.gh.mu.Lock()
	e.gh.logs[1] = "CHANGED\n"
	e.gh.mu.Unlock()
	code, out, _ := e.run()
	if code != ExitOK {
		t.Fatalf("second run failed: %d", code)
	}
	if strings.Contains(out, "CHANGED") {
		t.Fatal("cached log was not reused")
	}
	// --refresh re-downloads.
	code, out, _ = e.run("--refresh")
	if code != ExitOK {
		t.Fatalf("refresh run failed: %d", code)
	}
	code, out, _ = e.run("logs", "--job", "test-linux", "--refresh")
	if code != ExitOK || !strings.Contains(out, "CHANGED") {
		t.Fatalf("refresh did not re-download: %d\n%s", code, out)
	}
}

func TestNoLogsFlagSkipsRetrieval(t *testing.T) {
	e := newTestEnv(t)
	code, out, errOut := e.run("--no-logs")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	if strings.Contains(out, "available jobs retrieved") {
		t.Fatalf("retrieval section should be omitted:\n%s", out)
	}
}

func TestTruncationIsReported(t *testing.T) {
	e := newTestEnv(t)
	code, out, errOut := e.run("logs", "--job", "test-windows", "--limit", "2")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	if strings.Count(strings.TrimSpace(out), "\n") != 1 {
		t.Fatalf("expected 2 lines, got:\n%s", out)
	}
	// The scan stops at the cap, so no total is known: the message must not
	// claim one (it used to say "first 2 of 2 lines" for a 3-line log).
	const want = "rnv: truncated test-windows: showing first 2 lines (more remain); full log: "
	if !strings.Contains(errOut, want) {
		t.Fatalf("truncation message = %q, want it to contain %q", errOut, want)
	}
	if strings.Contains(errOut, " of ") {
		t.Fatalf("truncation message still claims a total: %s", errOut)
	}
}

// A grep that stops at --limit cannot know how many matches the log holds, so
// its note must not present the matches it happened to see as a total.
func TestGrepLimitNoteDoesNotClaimTotal(t *testing.T) {
	e := newTestEnv(t)
	var b strings.Builder
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&b, "line %d: some error: boom\n", i)
	}
	e.gh.logs[2] = b.String()
	code, out, errOut := e.run("logs", "--job", "test-windows", "--grep", "error", "--limit", "2")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	if got := strings.Count(out, "test-windows:"); got != 2 {
		t.Fatalf("printed %d match lines, want 2:\n%s", got, out)
	}
	if !strings.Contains(errOut, "more may remain") {
		t.Fatalf("note does not say more may remain: %q", errOut)
	}
	if strings.Contains(errOut, "matches") {
		t.Fatalf("note claims a match count it did not observe: %q", errOut)
	}
}

// A chunked scan must be indistinguishable from a serial one: same matches, same
// line numbers, same blank-line separators. The threshold is lowered so the same
// log is scanned both ways.
func TestChunkedGrepOutputMatchesSerial(t *testing.T) {
	e := newTestEnv(t)
	var b strings.Builder
	for i := 1; i <= 400; i++ {
		if i%37 == 0 {
			fmt.Fprintf(&b, "line %d: error: boom\n", i)
		} else {
			fmt.Fprintf(&b, "line %d: ordinary output\n", i)
		}
	}
	e.gh.logs[2] = b.String()

	old := chunkedGrepMinBytes
	defer func() { chunkedGrepMinBytes = old }()
	chunkedGrepMinBytes = 1 << 30
	_, serial, _ := e.run("logs", "--job", "test-windows", "--grep", "error")
	chunkedGrepMinBytes = 0
	_, chunked, _ := e.run("logs", "--job", "test-windows", "--grep", "error")
	if serial != chunked {
		t.Fatalf("chunked output differs:\n--- serial ---\n%s\n--- chunked ---\n%s", serial, chunked)
	}
	if got := strings.Count(serial, "error: boom"); got != 10 {
		t.Fatalf("matched %d lines, want 10:\n%s", got, serial)
	}

}

// A sparse line index replaces the chunked path's sequential pre-pass; the
// rendered output must still be the serial output, byte for byte, including
// for logs with empty lines, very long lines and no trailing newline.
func TestChunkedGrepWithIndexMatchesSerial(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	var b strings.Builder
	for b.Len() < 3<<20 {
		switch rng.Intn(8) {
		case 0:
			b.WriteString("\n")
		case 1:
			b.WriteString(strings.Repeat("z", 1+rng.Intn(400000)) + "\n")
		case 2:
			fmt.Fprintf(&b, "line %d: error: boom\n", b.Len())
		case 3:
			fmt.Fprintf(&b, "error: nested error: error:\n")
		default:
			fmt.Fprintf(&b, "line %d: ordinary output\n", b.Len())
		}
	}
	// No trailing newline on the last line.
	data := []byte(strings.TrimSuffix(b.String(), "\n"))
	path := filepath.Join(t.TempDir(), "log.txt")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	idx := inspection.NewLineIndexBuilder(inspection.LineIndexStep)
	idx.Add(data)
	index := idx.Entries()
	if len(index) == 0 {
		t.Fatal("test log produced no index entries")
	}

	var a App
	opt := Options{Grep: "error", GrepRe: regexp.MustCompile("error")}
	fopt := matchOptions(opt)
	base := retrieval.JobResult{Job: github.Job{Name: "job"}, State: retrieval.Complete, Path: path}
	var want bytes.Buffer
	if _, err := a.writeMatchesTo(context.Background(), fopt, opt, base, &want); err != nil {
		t.Fatal(err)
	}
	if want.Len() == 0 {
		t.Fatal("serial scan found nothing")
	}
	for _, tc := range []struct {
		name  string
		index []inspection.LineIndexEntry
	}{
		{"with index", index},
		{"without index", nil},
	} {
		res := base
		res.LineIndex = tc.index
		for _, workers := range []int{2, 3, 8} {
			var got bytes.Buffer
			if _, err := a.writeMatchesChunked(context.Background(), fopt, opt, res, &got, int64(len(data)), workers); err != nil {
				t.Fatalf("%s workers %d: %v", tc.name, workers, err)
			}
			if got.String() != want.String() {
				t.Fatalf("%s workers %d: chunked output differs from serial", tc.name, workers)
			}
		}
	}
}

// A worker that cannot open its chunk has a read failure, not a write failure:
// it must be reported as a "cannot read log" note with a nil error, matching
// the serial path, rather than wrapped as errWriteFailed.
func TestChunkedReadFailureIsNotAWriteFailure(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&b, "line %d error: boom\n", i)
	}
	path := filepath.Join(t.TempDir(), "log.txt")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	// Force every chunk open to fail. The initial open and split still succeed
	// (they use os.Open directly), so the failure lands in the workers.
	old := openChunkFile
	defer func() { openChunkFile = old }()
	openChunkFile = func(string) (*os.File, error) { return nil, errors.New("injected open failure") }

	var a App
	opt := Options{Grep: "error", GrepRe: regexp.MustCompile("error")}
	fopt := matchOptions(opt)
	res := retrieval.JobResult{Job: github.Job{Name: "job"}, State: retrieval.Complete, Path: path}
	notes, err := a.writeMatchesChunked(context.Background(), fopt, opt, res, io.Discard, int64(len(b.String())), 4)
	if err != nil {
		t.Fatalf("read failure returned error %v, want a read note and nil error", err)
	}
	if len(notes) == 0 || !strings.Contains(notes[0], "cannot read log") {
		t.Fatalf("notes = %v, want a cannot-read-log note", notes)
	}
}

// The chunked path exists so one huge log can use more than one core. Both
// sub-benchmarks scan the same bytes and render the same matches, so the ratio
// is the fan-out's real payoff.
func BenchmarkGrepOneHugeLog(b *testing.B) {
	const lines = 400000
	var buf bytes.Buffer
	for i := 0; i < lines; i++ {
		if i%50000 == 0 {
			fmt.Fprintf(&buf, "step %d: error: boom\n", i)
		} else {
			buf.WriteString("  ordinary output line with a reasonable width\n")
		}
	}
	data := buf.Bytes()
	path := filepath.Join(b.TempDir(), "log.txt")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		b.Fatal(err)
	}
	opt := Options{Grep: "error: boom", GrepRe: regexp.MustCompile("error: boom")}
	fopt := matchOptions(opt)
	res := retrieval.JobResult{Job: github.Job{Name: "job"}, State: retrieval.Complete, Path: path}
	var a App

	b.Run("serial", func(b *testing.B) {
		b.SetBytes(int64(len(data)))
		for i := 0; i < b.N; i++ {
			if _, err := a.writeMatchesTo(context.Background(), fopt, opt, res, io.Discard); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("chunked", func(b *testing.B) {
		b.SetBytes(int64(len(data)))
		for i := 0; i < b.N; i++ {
			if _, err := a.writeMatchesChunked(context.Background(), fopt, opt, res, io.Discard, int64(len(data)), 8); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// A cap that lands inside a match block must not overshoot --limit: the
// after-context goes first, then leading context, and the match line is kept.
func TestLimitTruncatesWithinMatchBlock(t *testing.T) {
	e := newTestEnv(t)
	e.gh.logs[2] = "step 1\nsome error: boom\nstep 3\n"
	code, out, errOut := e.run("logs", "--job", "test-windows", "--grep", "error", "--context", "1", "--limit", "2")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	if got := strings.Count(strings.TrimSpace(out), "\n") + 1; got != 2 {
		t.Fatalf("printed %d lines, want exactly 2:\n%s", got, out)
	}
	if !strings.Contains(out, "test-windows:2: some error: boom") {
		t.Fatalf("match line dropped when the cap hit the block:\n%s", out)
	}
	if strings.Contains(out, "test-windows:3- step 3") {
		t.Fatalf("after-context kept past the cap:\n%s", out)
	}
}

// --limit 0 means "no cap", not "print nothing".
func TestLimitZeroMeansNoCap(t *testing.T) {
	e := newTestEnv(t)
	code, out, errOut := e.run("logs", "--job", "test-windows", "--limit", "0")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	if strings.Contains(errOut, "truncated") {
		t.Fatalf("--limit 0 must not truncate: %s", errOut)
	}
	if strings.TrimSpace(out) == "" {
		t.Fatal("--limit 0 printed nothing")
	}
}

// A discarded stream is a character device on Unix and Windows alike, but it is
// not a terminal: color must not be emitted into it.
func TestDefaultIsTerminalExcludesDevNull(t *testing.T) {
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	defer devNull.Close()
	if defaultIsTerminal(devNull) {
		t.Fatalf("%s was treated as a terminal", os.DevNull)
	}
	if defaultIsTerminal(io.Discard) {
		t.Fatal("a non-file writer was treated as a terminal")
	}
}

// -oPATH is the attached form of -o PATH, symmetric with --out=PATH.
func TestAttachedShortOutFlag(t *testing.T) {
	opt, err := ParseArgs([]string{"export", "-oout.log"})
	if err != nil {
		t.Fatalf("-oout.log rejected: %v", err)
	}
	if opt.Out != "out.log" {
		t.Fatalf("out = %q, want %q", opt.Out, "out.log")
	}
	opt, err = ParseArgs([]string{"export", "--out=x.log"})
	if err != nil || opt.Out != "x.log" {
		t.Fatalf("--out=x.log: out=%q err=%v", opt.Out, err)
	}
}

// A value flag consumes the next argument even when it looks like a flag, so a
// pattern such as "-error" works. A parser refactor must not break this.
func TestGrepValueMayLookLikeAFlag(t *testing.T) {
	opt, err := ParseArgs([]string{"logs", "--grep", "-error"})
	if err != nil {
		t.Fatalf("--grep -error rejected: %v", err)
	}
	if opt.Grep != "-error" {
		t.Fatalf("grep = %q, want %q", opt.Grep, "-error")
	}
}

// A command-specific flag must name where it does apply, otherwise the user is
// left guessing which command they meant.
func TestCommandFlagErrorExplainsScope(t *testing.T) {
	_, err := ParseArgs([]string{"jobs", "--grep", "error"})
	if err == nil {
		t.Fatal("expected --grep on jobs to be rejected")
	}
	if !strings.Contains(err.Error(), "logs") {
		t.Fatalf("err = %v, want it to name the command that applies", err)
	}
}

func TestPlainFlagDisablesColor(t *testing.T) {
	e := newTestEnv(t)
	code, out, _ := e.run("--plain")
	if code != ExitOK {
		t.Fatalf("exit = %d", code)
	}
	if strings.Contains(out, "\x1b[") {
		t.Fatalf("ANSI escape emitted with --plain:\n%q", out)
	}
}

func TestExportRefusesDangerousTarget(t *testing.T) {
	e := newTestEnv(t)
	for _, target := range []string{".", ".."} {
		code, _, errOut := e.run("export", "-o", target, "--force")
		if code != ExitFailure {
			t.Fatalf("target %q: exit = %d (stderr %s)", target, code, errOut)
		}
		if !strings.Contains(errOut, "refusing") {
			t.Fatalf("target %q: stderr = %s", target, errOut)
		}
	}
}

// --timeout must be able to raise the per-request timeout, not only lower it:
// the tool's own hint recommends it as the remedy for slow downloads.
func TestTimeoutRaisesRequestTimeout(t *testing.T) {
	a := New(io.Discard, io.Discard)
	c := a.newClient(Options{Timeout: 5 * time.Minute}, github.Credentials{})
	if c.HTTP.Timeout != 5*time.Minute {
		t.Fatalf("request timeout = %v, want 5m0s", c.HTTP.Timeout)
	}
}

func TestTimeoutDefaultsToTwoMinutes(t *testing.T) {
	opt, err := ParseArgs(nil)
	if err != nil {
		t.Fatal(err)
	}
	a := New(io.Discard, io.Discard)
	c := a.newClient(opt, github.Credentials{})
	if c.HTTP.Timeout != 120*time.Second {
		t.Fatalf("request timeout = %v, want 2m0s", c.HTTP.Timeout)
	}
}

// Cancellation must be distinguishable from a network failure so scripts can
// tell a user interrupt from a real error.
func TestExitCodeForInterrupt(t *testing.T) {
	if got := exitCodeFor(context.Canceled); got != ExitInterrupted {
		t.Fatalf("cancel exit = %d, want %d", got, ExitInterrupted)
	}
	if got := exitCodeFor(errors.Join(context.Canceled)); got != ExitInterrupted {
		t.Fatalf("wrapped cancel exit = %d, want %d", got, ExitInterrupted)
	}
	if got := exitCodeFor(context.DeadlineExceeded); got != ExitNetwork {
		t.Fatalf("deadline exit = %d, want %d", got, ExitNetwork)
	}
}

// Ambiguity is an environmental condition, not a bad invocation: the run
// exists, it just cannot be singled out.
func TestExitCodeForAmbiguousSelection(t *testing.T) {
	if got := exitCodeFor(discovery.ErrAmbiguousRun); got != ExitUnavailable {
		t.Fatalf("ambiguous run exit = %d, want %d", got, ExitUnavailable)
	}
	if got := exitCodeFor(errors.Join(discovery.ErrAmbiguousRun)); got != ExitUnavailable {
		t.Fatalf("wrapped ambiguous exit = %d, want %d", got, ExitUnavailable)
	}
	if got := exitCodeFor(discovery.ErrNoMatchingRun); got != ExitUnavailable {
		t.Fatalf("no-match exit = %d, want %d", got, ExitUnavailable)
	}
	if got := exitCodeFor(discovery.ErrAmbiguousRepo); got != ExitUnavailable {
		t.Fatalf("ambiguous repo exit = %d, want %d", got, ExitUnavailable)
	}
	if got := exitCodeFor(discovery.ErrNoGitHubRemote); got != ExitUnavailable {
		t.Fatalf("no-remote exit = %d, want %d", got, ExitUnavailable)
	}
}

// A log that is exactly as long as --limit must not be reported as truncated:
// nothing was omitted. The scan stops after the cap-th line without knowing
// whether more follows, so the decision needs the remainder of the file.
func TestLimitExactlyAtFileLengthIsNotTruncated(t *testing.T) {
	e := newTestEnv(t)
	e.gh.logs[2] = "one\ntwo\n"
	code, out, errOut := e.run("logs", "--job", "test-windows", "--limit", "2")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	if got := strings.Count(strings.TrimSpace(out), "\n") + 1; got != 2 {
		t.Fatalf("printed %d lines, want 2:\n%s", got, out)
	}
	if strings.Contains(errOut, "truncated") {
		t.Fatalf("a log exactly as long as --limit was reported truncated: %s", errOut)
	}
}

// A trailing newline on the cap-th line is still exactly the cap, not one more
// line: the truncation decision must not be fooled by the file's last byte.
func TestLimitAtFileLengthWithTrailingNewline(t *testing.T) {
	e := newTestEnv(t)
	e.gh.logs[2] = "one\ntwo\n\n"
	code, _, errOut := e.run("logs", "--job", "test-windows", "--limit", "3")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	if strings.Contains(errOut, "truncated") {
		t.Fatalf("3 lines with --limit 3 reported truncated: %s", errOut)
	}
}

// `show --no-logs` on a run without jobs asks for metadata only, and there is
// none: that is a complete (empty) listing rather than a failed retrieval.
// Without --no-logs the same run expected logs, so it is unavailable.
func TestNoLogsOnRunWithoutJobsIsNotAFailure(t *testing.T) {
	e := newTestEnv(t)
	e.gh.jobs = nil
	code, _, errOut := e.run("--no-logs")
	if code != ExitOK {
		t.Fatalf("show --no-logs exit = %d, want 0 (stderr: %s)", code, errOut)
	}
	// Machine-readable output must stay parseable on every exit-0 path.
	code, out, errOut := e.run("--no-logs", "--format", "json")
	if code != ExitOK {
		t.Fatalf("show --no-logs --format json exit = %d (stderr: %s)", code, errOut)
	}
	if !json.Valid([]byte(out)) {
		t.Fatalf("json output is not a valid document:\n%s", out)
	}
	var doc struct {
		Jobs []json.RawMessage `json:"jobs"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("json output does not decode: %v\n%s", err, out)
	}
	if len(doc.Jobs) != 0 {
		t.Fatalf("jobs = %d, want an empty list", len(doc.Jobs))
	}
	code, _, _ = e.run()
	if code != ExitUnavailable {
		t.Fatalf("show exit = %d, want %d", code, ExitUnavailable)
	}
}

// --no-logs is meaningful only for show: jobs never retrieves logs, so passing
// it there would be silently ignored.
func TestNoLogsRejectedForJobs(t *testing.T) {
	if _, err := ParseArgs([]string{"jobs", "--no-logs"}); err == nil {
		t.Fatal("--no-logs was accepted for jobs, which never retrieves logs")
	}
}

// A cancelled context must abort a scan on every path and be reported as a
// cancellation, never as a read note or a write failure.
func TestCancelledScanIsNotAFailureNote(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&b, "line %d error: boom\n", i)
	}
	path := filepath.Join(t.TempDir(), "log.txt")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var a App
	opt := Options{Grep: "error", GrepRe: regexp.MustCompile("error")}
	fopt := matchOptions(opt)
	res := retrieval.JobResult{Job: github.Job{Name: "job"}, State: retrieval.Complete, Path: path}
	size := int64(len(b.String()))

	for _, tc := range []struct {
		name string
		fn   func(io.Writer) ([]string, error)
	}{
		{"serial", func(w io.Writer) ([]string, error) { return a.writeMatchesTo(ctx, fopt, opt, res, w) }},
		{"chunked", func(w io.Writer) ([]string, error) {
			return a.writeMatchesChunked(ctx, fopt, opt, res, w, size, 4)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			notes, err := tc.fn(io.Discard)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			if len(notes) != 0 {
				t.Fatalf("notes = %v, want none for a cancelled scan", notes)
			}
		})
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := a.printFirstLines(ctx, f, res, 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("printFirstLines err = %v, want context.Canceled", err)
	}
	if err := a.printRawLog(ctx, Options{}, res); !errors.Is(err, context.Canceled) {
		t.Fatalf("printRawLog err = %v, want context.Canceled", err)
	}
	if err := a.printMatchLogs(ctx, opt, []retrieval.JobResult{res}); !errors.Is(err, context.Canceled) {
		t.Fatalf("printMatchLogs err = %v, want context.Canceled", err)
	}
}
