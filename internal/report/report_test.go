package report

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/0xA672/rnv/internal/discovery"
	"github.com/0xA672/rnv/internal/github"
	"github.com/0xA672/rnv/internal/inspection"
	"github.com/0xA672/rnv/internal/retrieval"
)

func fixture(t *testing.T) (discovery.Resolved, []github.Job, []retrieval.JobResult) {
	t.Helper()
	created := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	run := github.Run{
		ID: 123, RunNumber: 7, Attempt: 2, WorkflowID: 9, Name: "CI",
		Path: ".github/workflows/ci.yml", HeadSHA: "abcdef1234567890",
		HeadBranch: "main", Event: "push", Status: "completed",
		Conclusion: "failure", CreatedAt: created, RunStartedAt: created,
		HTMLURL: "https://github.com/owner/repo/actions/runs/123",
	}
	resolved := discovery.Resolved{
		Repo:       github.Repo{Owner: "owner", Name: "repo"},
		RepoSource: "origin",
		Selection:  discovery.Selection{Run: run, Reason: "most recent run"},
	}
	jobs := []github.Job{
		{
			ID: 10, Name: "test-linux", Status: "completed", Conclusion: "success",
			Steps: []github.Step{{Number: 1, Name: "Run tests", Status: "completed", Conclusion: "success"}},
		},
		{
			ID: 11, Name: "test-windows", Status: "completed", Conclusion: "failure",
			Steps: []github.Step{
				{Number: 1, Name: "Set up job", Status: "completed", Conclusion: "success"},
				{Number: 2, Name: "Run tests", Status: "completed", Conclusion: "failure"},
			},
		},
	}
	results := []retrieval.JobResult{
		{Job: jobs[0], State: retrieval.Complete, Bytes: 12, Lines: 2, Path: "/tmp/a.log", RetrievedAt: created},
		{Job: jobs[1], State: retrieval.Complete, Bytes: 30, Lines: 3, Path: "/tmp/b.log", RetrievedAt: created},
	}
	return resolved, jobs, results
}

func buildFixture(t *testing.T) *Report {
	t.Helper()
	resolved, jobs, results := fixture(t)
	return Build(Input{
		Resolved: resolved,
		Jobs:     jobs,
		Results:  results,
		Findings: map[int64][]inspection.Finding{
			11: {{Kind: "github-annotation", Line: 3, Text: "error: tests failed"}},
		},
		Now: time.Date(2026, 10, 5, 13, 0, 0, 0, time.UTC),
	})
}

func TestBuildReportFields(t *testing.T) {
	rep := buildFixture(t)
	if rep.SchemaVersion != SchemaVersion {
		t.Fatalf("schema = %d", rep.SchemaVersion)
	}
	if rep.Repository != "owner/repo" || rep.RunID != 123 || rep.Attempt != 2 {
		t.Fatalf("identity: %#v", rep)
	}
	if rep.Retrieval.Status != "complete" || rep.Retrieval.RetrievedJobs != 2 || rep.Retrieval.TotalJobs != 2 {
		t.Fatalf("retrieval: %#v", rep.Retrieval)
	}
	if got := len(rep.FailedJobs()); got != 1 || rep.FailedJobs()[0].Name != "test-windows" {
		t.Fatalf("failed jobs: %d", got)
	}
	if len(rep.Findings()) != 1 || rep.Findings()[0].Job != "test-windows" {
		t.Fatalf("findings: %#v", rep.Findings())
	}
	if rep.Jobs[1].FailedSteps[0] != "Run tests" {
		t.Fatalf("failed steps: %#v", rep.Jobs[1].FailedSteps)
	}
}

// A4: a scan that truncated over-long lines surfaces a warning so a job with no
// findings is not read as a clean log; the retrieval timestamp is exposed so a
// cached result's staleness is visible.
func TestBuildReportTruncationWarning(t *testing.T) {
	resolved, jobs, results := fixture(t)
	rep := Build(Input{
		Resolved:       resolved,
		Jobs:           jobs,
		Results:        results,
		TruncatedLines: map[int64]int{11: 3},
		Now:            time.Date(2026, 10, 5, 13, 0, 0, 0, time.UTC),
	})
	var found bool
	for _, w := range rep.Warnings {
		if strings.Contains(w, "test-windows") && strings.Contains(w, "3 line(s)") && strings.Contains(w, "prefix") {
			found = true
		}
	}
	if !found {
		t.Fatalf("truncation warning missing: %#v", rep.Warnings)
	}
	// A job with no truncation gets no such warning.
	for _, w := range rep.Warnings {
		if strings.Contains(w, "test-linux") && strings.Contains(w, "prefix") {
			t.Fatalf("unexpected truncation warning for a clean job: %q", w)
		}
	}
	if rep.Jobs[0].LogRetrievedAt == "" {
		t.Fatalf("LogRetrievedAt not populated: %#v", rep.Jobs[0])
	}
}

func TestReportJSONShape(t *testing.T) {
	data, err := buildFixture(t).JSON()
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["schema_version"].(float64) != 1 {
		t.Fatalf("schema_version = %v", doc["schema_version"])
	}
	if doc["repository"] != "owner/repo" {
		t.Fatalf("repository = %v", doc["repository"])
	}
	ret := doc["retrieval"].(map[string]any)
	if ret["status"] != "complete" || ret["retrieved_jobs"].(float64) != 2 || ret["total_jobs"].(float64) != 2 {
		t.Fatalf("retrieval = %#v", ret)
	}
	jobs := doc["jobs"].([]any)
	job := jobs[1].(map[string]any)
	if job["name"] != "test-windows" || job["log_status"] != "complete" {
		t.Fatalf("job = %#v", job)
	}
}

func TestPartialRetrievalReportsStatus(t *testing.T) {
	resolved, jobs, results := fixture(t)
	results[1] = retrieval.JobResult{Job: jobs[1], State: retrieval.Missing, Reason: "no log available"}
	rep := Build(Input{Resolved: resolved, Jobs: jobs, Results: results})
	if rep.Retrieval.Status != "partial" || rep.Retrieval.RetrievedJobs != 1 {
		t.Fatalf("retrieval = %#v", rep.Retrieval)
	}
	if len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "test-windows") {
		t.Fatalf("warnings = %#v", rep.Warnings)
	}
	if rep.Complete() {
		t.Fatal("partial retrieval must not report complete")
	}
}

func TestTextOutput(t *testing.T) {
	var b strings.Builder
	buildFixture(t).WriteText(&b, Style{})
	out := b.String()
	for _, want := range []string{"Runventory", "Repository:", "FAIL", "test-windows", "Run tests", "available jobs retrieved"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

func TestLLMOutput(t *testing.T) {
	var b strings.Builder
	buildFixture(t).WriteLLM(&b)
	out := b.String()
	for _, want := range []string{"## Identity", "## Conclusion", "## Failed jobs", "## Logs", "## Retrieval completeness", "source:"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

// The summary sits directly under the job list, so its counts must add up to
// that list. A job that is still running carries an empty conclusion, and a
// conclusion GitHub adds later is unknown here: neither may vanish from the
// counts.
func TestJobSummaryAccountsForEveryJob(t *testing.T) {
	jobs := []Job{
		{Name: "passed", Conclusion: "success"},
		{Name: "failed", Conclusion: "failure"},
		{Name: "skipped", Conclusion: "skipped"},
		{Name: "running", Conclusion: ""},
		{Name: "future", Conclusion: "some_future_conclusion"},
	}
	got := jobSummary(jobs)
	for _, want := range []string{"1 passed", "1 failed", "1 not run", "2 other"} {
		if !strings.Contains(got, want) {
			t.Fatalf("jobSummary = %q, missing %q", got, want)
		}
	}
}

func TestSlug(t *testing.T) {
	cases := map[string]string{
		"test-windows":       "test-windows",
		"Test / Linux (x64)": "test-linux-x64",
		"  weird__name..  ":  "weird__name",
		"..":                 "",
		"":                   "",
		"a//b":               "a-b",
	}
	for in, want := range cases {
		if got := Slug(in); got != want {
			t.Fatalf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUniqueSlugs(t *testing.T) {
	slugs := uniqueSlugs([]Job{{ID: 1, Name: "test"}, {ID: 2, Name: "test"}, {ID: 3, Name: "Test!"}})
	if slugs[1] != "test" || slugs[2] != "test-2" || slugs[3] != "test-3" {
		t.Fatalf("slugs = %#v", slugs)
	}
}

func TestUniqueSlugsCollisionWithExplicitSuffix(t *testing.T) {
	cases := [][]string{
		{"test", "test", "test-2"},
		{"test-2", "test", "test"},
		{"test", "test-2", "test"},
	}
	for _, names := range cases {
		jobs := make([]Job, 0, len(names))
		for i, name := range names {
			jobs = append(jobs, Job{ID: int64(i + 1), Name: name})
		}
		slugs := uniqueSlugs(jobs)
		seen := map[string]int64{}
		for id, slug := range slugs {
			if other, clash := seen[slug]; clash {
				t.Fatalf("names %v produced duplicate slug %q for jobs %d and %d", names, slug, other, id)
			}
			seen[slug] = id
		}
		if len(seen) != len(jobs) {
			t.Fatalf("names %v produced %d slugs for %d jobs", names, len(seen), len(jobs))
		}
	}
}

func TestUniqueSlugsFallbackCollision(t *testing.T) {
	jobs := []Job{
		{ID: 3, Name: ""},      // falls back to job-3
		{ID: 9, Name: "job-3"}, // explicit name that collides with the fallback
	}
	slugs := uniqueSlugs(jobs)
	if slugs[3] != "job-3" {
		t.Fatalf("fallback slug = %q", slugs[3])
	}
	if slugs[9] == slugs[3] {
		t.Fatalf("explicit job-3 collided with fallback: %#v", slugs)
	}
}

// Windows treats these as device names even with an extension, so a job named
// "con" must not produce jobs/con.log.
func TestSlugAvoidsReservedDeviceNames(t *testing.T) {
	cases := map[string]string{
		"CON":     "job-con",
		"nul":     "job-nul",
		"AUX":     "job-aux",
		"COM1":    "job-com1",
		"lpt9":    "job-lpt9",
		"con.log": "job-con.log",
		"console": "console",
		"com0":    "com0",
	}
	for in, want := range cases {
		if got := Slug(in); got != want {
			t.Fatalf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSlugKeepsNonASCII(t *testing.T) {
	if got := Slug("部署 / Linux"); got != "部署-linux" {
		t.Fatalf("Slug() = %q, want 部署-linux", got)
	}
}

// Job names come from user-authored workflow YAML and must not be able to break
// single-line report fields or inject fake log headers.
func TestOneLineSanitizesControlCharacters(t *testing.T) {
	got := oneLine("evil\n# ===== job: other\x1b[31m\tname\r")
	if strings.ContainsAny(got, "\n\r\t\x1b") {
		t.Fatalf("control characters survived: %q", got)
	}
	if !strings.HasPrefix(got, "evil # ===== job: other") {
		t.Fatalf("unexpected sanitized value: %q", got)
	}
}

func TestOneLineCapsLength(t *testing.T) {
	got := oneLine(strings.Repeat("a", 500))
	if n := len([]rune(got)); n > 201 {
		t.Fatalf("length = %d runes, want <= 201", n)
	}
}

type delayedReadCloser struct {
	r       io.Reader
	delay   time.Duration
	once    sync.Once
	onClose func()
}

func (d *delayedReadCloser) Read(p []byte) (int, error) {
	d.once.Do(func() { time.Sleep(d.delay) })
	return d.r.Read(p)
}

func (d *delayedReadCloser) Close() error {
	d.onClose()
	return nil
}

// Phase 1 is network-bound with no ordering dependency, so log reads must
// overlap. Report order must still determine the exported file order.
func TestExportPhaseOneRunsConcurrently(t *testing.T) {
	const jobs = 8
	rep := &Report{Repository: "owner/repo", RunID: 1, Attempt: 1}
	for i := 0; i < jobs; i++ {
		rep.Jobs = append(rep.Jobs, Job{
			ID:         int64(i + 1),
			Name:       fmt.Sprintf("job-%d", i+1),
			Conclusion: "success",
			LogStatus:  "complete",
		})
	}
	var inFlight, maxInFlight int32
	target := filepath.Join(t.TempDir(), "out")
	sum, err := Write(rep, ExportOptions{
		Dir: target,
		Read: func(int64) (io.ReadCloser, error) {
			cur := atomic.AddInt32(&inFlight, 1)
			for {
				old := atomic.LoadInt32(&maxInFlight)
				if cur <= old || atomic.CompareAndSwapInt32(&maxInFlight, old, cur) {
					break
				}
			}
			return &delayedReadCloser{
				r:       strings.NewReader("log\n"),
				delay:   10 * time.Millisecond,
				onClose: func() { atomic.AddInt32(&inFlight, -1) },
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&maxInFlight); got < 2 {
		t.Fatalf("max concurrent reads = %d, want overlapping work", got)
	}
	if sum.Jobs != jobs {
		t.Fatalf("exported jobs = %d, want %d", sum.Jobs, jobs)
	}
	for i := 0; i < jobs; i++ {
		want := fmt.Sprintf("jobs/job-%d.log", i+1)
		if sum.Files[i] != want {
			t.Fatalf("file %d = %q, want %q", i, sum.Files[i], want)
		}
	}
}

func TestExportDirectory(t *testing.T) {
	rep := buildFixture(t)
	logs := map[int64][]byte{
		10: []byte("linux ok\n"),
		11: []byte("line1\nerror: tests failed\nline3\n"),
	}
	parent := t.TempDir()
	target := filepath.Join(parent, "ci-report")
	sum, err := Write(rep, ExportOptions{
		Dir: target,
		Read: func(jobID int64) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(logs[jobID])), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Single || sum.Jobs != 2 || len(sum.Files) != 5 {
		t.Fatalf("summary = %#v", sum)
	}
	for _, name := range []string{"summary.md", "metadata.json", "full.log", "jobs/test-linux.log", "jobs/test-windows.log"} {
		path := filepath.Join(target, filepath.FromSlash(name))
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("missing %s: %v", name, err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(target, "jobs", "test-windows.log"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != string(logs[11]) {
		t.Fatalf("log content not preserved verbatim: %q", raw)
	}
	meta, err := os.ReadFile(filepath.Join(target, "metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		SchemaVersion int `json:"schema_version"`
		Jobs          []struct {
			Name    string `json:"name"`
			LogFile string `json:"log_file"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(meta, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.SchemaVersion != 1 || doc.Jobs[1].LogFile != "jobs/test-windows.log" {
		t.Fatalf("metadata = %#v", doc)
	}
	// Findings now reference the exported file.
	if rep.Jobs[1].Findings[0].Source != "jobs/test-windows.log" {
		t.Fatalf("finding source = %q", rep.Jobs[1].Findings[0].Source)
	}
	// No stray temp directories remain.
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".rnv-export-") {
			t.Fatalf("leftover temp dir %s", e.Name())
		}
	}
}

func TestExportRefusesExistingTarget(t *testing.T) {
	rep := buildFixture(t)
	read := func(int64) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("x\n")), nil }
	target := t.TempDir()
	if _, err := Write(rep, ExportOptions{Dir: target, Read: read}); !errors.Is(err, ErrExportExists) {
		t.Fatalf("err = %v, want ErrExportExists", err)
	}
	if _, err := Write(rep, ExportOptions{Dir: target, Read: read, Force: true}); err != nil {
		t.Fatalf("force export failed: %v", err)
	}
}

func TestExportSingleJobFile(t *testing.T) {
	rep := buildFixture(t)
	target := filepath.Join(t.TempDir(), "windows.log")
	sum, err := Write(rep, ExportOptions{
		Dir:         target,
		SingleJobID: 11,
		Read:        func(int64) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("raw log\n")), nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sum.Single {
		t.Fatalf("expected a single-file export")
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "raw log\n" {
		t.Fatalf("content = %q err %v", data, err)
	}
	if _, err := Write(rep, ExportOptions{Dir: target, SingleJobID: 11, Read: func(int64) (io.ReadCloser, error) {
		return nil, errors.New("unexpected read")
	}}); !errors.Is(err, ErrExportExists) {
		t.Fatalf("expected ErrExportExists, got %v", err)
	}
}

func TestExportReportsUnavailableLogs(t *testing.T) {
	resolved, jobs, results := fixture(t)
	results[1] = retrieval.JobResult{Job: jobs[1], State: retrieval.Missing, Reason: "expired"}
	rep := Build(Input{Resolved: resolved, Jobs: jobs, Results: results})
	target := filepath.Join(t.TempDir(), "out")
	sum, err := Write(rep, ExportOptions{
		Dir: target,
		Read: func(jobID int64) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("ok\n")), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sum.Unavailable) != 1 || !strings.Contains(sum.Unavailable[0], "test-windows") {
		t.Fatalf("unavailable = %#v", sum.Unavailable)
	}
	if sum.Jobs != 1 {
		t.Fatalf("jobs = %d", sum.Jobs)
	}
}

// A long name must be truncated on a rune boundary without panicking. The
// previous truncation indexed s[len(s)] after shortening s, which is out of
// range, so every job name longer than the cap crashed the export.
func TestSlugTruncatesLongNamesSafely(t *testing.T) {
	for _, name := range []string{
		strings.Repeat("a", maxSlugBytes*3),
		strings.Repeat("é", maxSlugBytes), // 2-byte runes on an odd boundary
		strings.Repeat("現", maxSlugBytes), // 3-byte runes
		strings.Repeat("🙂", maxSlugBytes), // 4-byte runes
		strings.Repeat("ab-cd.", maxSlugBytes),
	} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("Slug(%d bytes) panicked: %v", len(name), r)
				}
			}()
			got := Slug(name)
			if len(got) > maxSlugBytes {
				t.Fatalf("slug of %d bytes is %d bytes, over the cap", len(name), len(got))
			}
			if !utf8.ValidString(got) {
				t.Fatalf("slug of %d bytes is not valid UTF-8: %q", len(name), got)
			}
		}()
	}
	// Names made of letters must survive truncation: an empty slug would push
	// the job onto the job-<id> fallback and lose the readable name entirely.
	for _, name := range []string{
		strings.Repeat("a", maxSlugBytes*3),
		strings.Repeat("é", maxSlugBytes),
		strings.Repeat("現", maxSlugBytes),
		strings.Repeat("ab-cd.", maxSlugBytes),
	} {
		if got := Slug(name); got == "" {
			t.Fatalf("slug of %d letter bytes is empty", len(name))
		}
	}
}

// The cap is inclusive: a name exactly at the cap is not truncated at all.
func TestSlugAtExactCapIsUnchanged(t *testing.T) {
	name := strings.Repeat("a", maxSlugBytes)
	if got := Slug(name); got != name {
		t.Fatalf("slug at the cap = %q (len %d), want the name unchanged", got, len(got))
	}
}

// Many identical names must not be quadratic. The suffix probe is memoized per
// base, so this is linear in the job count.
func TestUniqueSlugsManyDuplicates(t *testing.T) {
	const n = 20000
	jobs := make([]Job, 0, n)
	for i := 0; i < n; i++ {
		jobs = append(jobs, Job{ID: int64(i + 1), Name: "test"})
	}
	start := time.Now()
	slugs := uniqueSlugs(jobs)
	d := time.Since(start)
	if len(slugs) != n {
		t.Fatalf("got %d slugs, want %d", len(slugs), n)
	}
	seen := map[string]bool{}
	for _, s := range slugs {
		if seen[s] {
			t.Fatalf("duplicate slug %q", s)
		}
		seen[s] = true
	}
	if d > 2*time.Second {
		t.Fatalf("uniqueSlugs(%d) took %v; the suffix probe is not memoized", n, d)
	}
}

// Collision under a truncated base: two 200-byte names that share a prefix and
// a distinct explicit suffix must still get distinct files.
func TestUniqueSlugsTruncatedBases(t *testing.T) {
	long := ""
	for i := 0; i < 300; i++ {
		long += "a"
	}
	jobs := []Job{
		{ID: 1, Name: long + "-2"},
		{ID: 2, Name: long},
		{ID: 3, Name: long},
	}
	slugs := uniqueSlugs(jobs)
	seen := map[string]bool{}
	for id, s := range slugs {
		if seen[s] {
			t.Fatalf("job %d collides on %q", id, s)
		}
		seen[s] = true
		if len(s) > maxSlugBytes {
			t.Fatalf("slug %q is longer than the cap", s)
		}
	}
}
