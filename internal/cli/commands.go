package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/0xA672/rnv/internal/cache"
	"github.com/0xA672/rnv/internal/discovery"
	"github.com/0xA672/rnv/internal/github"
	"github.com/0xA672/rnv/internal/inspection"
	"github.com/0xA672/rnv/internal/report"
	"github.com/0xA672/rnv/internal/retrieval"
)

// cmdShow inspects the selected run and prints a summary.
func (a *App) cmdShow(ctx context.Context, opt Options, client *github.Client, store *cache.Store, resolved discovery.Resolved, jobs []github.Job) int {
	var (
		results []retrieval.JobResult
		res     *retrieval.Result
	)
	if !opt.NoLogs {
		var err error
		res, err = a.retrieve(ctx, opt, client, store, resolved, jobs)
		if err != nil {
			return a.fail(err)
		}
		results = res.Jobs
	}
	rep := a.buildReport(resolved, jobs, results, a.extractFindings(opt, results))
	if code := a.writeReport(rep, opt); code != ExitOK {
		return code
	}
	if code := a.checkIncomplete(res); code != ExitOK {
		return code
	}
	return a.checkConclusion(resolved, opt)
}

// cmdJobs lists jobs without retrieving logs.
func (a *App) cmdJobs(_ context.Context, opt Options, _ *github.Client, _ *cache.Store, resolved discovery.Resolved, jobs []github.Job) int {
	if opt.Failed {
		filtered, err := discovery.SelectJobs(jobs, discovery.JobFilter{FailedOnly: true})
		if err != nil {
			return a.fail(err)
		}
		if len(filtered) == 0 {
			fmt.Fprintf(a.Stdout, "run #%d has no failed jobs\n", runNumberOf(resolved.Selection.Run))
			return a.checkConclusion(resolved, opt)
		}
		jobs = filtered
	}
	rep := a.buildReport(resolved, jobs, nil, nil)
	if opt.Format == "json" {
		data, err := json.MarshalIndent(rep.Jobs, "", "  ")
		if err != nil {
			a.errorf("rnv: %v", err)
			return ExitFailure
		}
		fmt.Fprintf(a.Stdout, "%s\n", data)
		return a.checkConclusion(resolved, opt)
	}
	if opt.Format == "llm" {
		rep.WriteLLM(a.Stdout)
		return a.checkConclusion(resolved, opt)
	}

	st := report.Style{Color: a.useColor(opt)}
	run := resolved.Selection.Run
	fmt.Fprintf(a.Stdout, "Run #%d attempt %d in %s — %s (%s)\n\n",
		runNumberOf(run), run.Attempt, resolved.Repo, run.WorkflowLabel(), orUnknown(run.Conclusion))
	var passed, failed, skipped, other int
	for _, j := range jobs {
		badge := st.StatusBadge(j.Conclusion, j.Status)
		line := fmt.Sprintf("  %s %s", badge, j.Name)
		if steps := j.FailedSteps(); len(steps) > 0 {
			names := make([]string, 0, len(steps))
			for _, s := range steps {
				names = append(names, s.Name)
			}
			line += "   failed steps: " + strings.Join(names, ", ")
		}
		fmt.Fprintln(a.Stdout, line)
		switch j.Conclusion {
		case "success":
			passed++
		case "failure", "timed_out", "startup_failure":
			failed++
		case "skipped":
			skipped++
		default:
			other++
		}
	}
	fmt.Fprintf(a.Stdout, "\n%d jobs: %d passed, %d failed, %d skipped, %d other\n",
		len(jobs), passed, failed, skipped, other)
	return a.checkConclusion(resolved, opt)
}

// cmdJob inspects one job in detail.
func (a *App) cmdJob(ctx context.Context, opt Options, client *github.Client, store *cache.Store, resolved discovery.Resolved, jobs []github.Job) int {
	selected, err := discovery.SelectJobs(jobs, discovery.JobFilter{Name: opt.Job})
	if err != nil {
		return a.fail(err)
	}
	job := selected[0]
	res, err := a.retrieve(ctx, opt, client, store, resolved, selected)
	if err != nil {
		return a.fail(err)
	}
	if len(res.Jobs) == 0 {
		// Retrieval is expected to return one result per selected job; a missing
		// result is a bug, but an index panic would exit 2 and read as a usage
		// error to scripts.
		return a.fail(fmt.Errorf("retrieval returned no result for job %s", job.Name))
	}
	rep := a.buildReport(resolved, selected, res.Jobs, a.extractFindings(opt, res.Jobs))
	jobReport := rep.Jobs[0]

	if opt.Format == "json" {
		data, err := json.MarshalIndent(jobReport, "", "  ")
		if err != nil {
			a.errorf("rnv: %v", err)
			return ExitFailure
		}
		fmt.Fprintf(a.Stdout, "%s\n", data)
	} else if opt.Format == "llm" {
		rep.WriteLLM(a.Stdout)
	} else {
		a.printJobDetail(job, jobReport, res.Jobs[0].Path, opt)
	}

	if code := a.checkIncomplete(res); code != ExitOK {
		return code
	}
	return a.checkConclusion(resolved, opt)
}

func (a *App) printJobDetail(job github.Job, jr report.Job, logPath string, opt Options) {
	st := report.Style{Color: a.useColor(opt)}
	printf := func(format string, args ...any) { fmt.Fprintf(a.Stdout, format, args...) }

	printf("Job: %s\n", jr.Name)
	printf("  %-10s %d\n", "ID:", jr.ID)
	printf("  %-10s %s (%s)\n", "Status:", jr.Status, st.StatusBadge(jr.Conclusion, jr.Status))
	printf("  %-10s %s — %d lines, %s\n", "Log:", jr.LogStatus, jr.LogLines, humanBytes(jr.LogBytes))
	if jr.LogCached {
		printf("  %-10s yes\n", "Cached:")
	}
	if jr.LogReason != "" {
		printf("  %-10s %s\n", "Note:", jr.LogReason)
	}

	printf("\n%s\n", "Steps")
	if len(job.Steps) == 0 {
		printf("  (no steps recorded)\n")
	}
	for _, s := range job.Steps {
		printf("  %s %s\n", st.StatusBadge(s.Conclusion, s.Status), s.Name)
	}

	if len(jr.Findings) > 0 {
		printf("\n%s\n", "Findings (heuristic, not exhaustive)")
		for _, f := range jr.Findings {
			printf("  line %d (%s) %s\n", f.Line, f.Kind, truncateText(f.Text, 160))
		}
	}

	if jr.LogStatus == string(retrieval.Complete) || jr.LogStatus == string(retrieval.Partial) {
		a.printLogTail(logPath, 20)
	}
}

// printLogTail prints the last n lines of a job log with an explicit label. The
// tail is read backward in bounded chunks, so a large log costs only its tail.
func (a *App) printLogTail(logPath string, n int) {
	if logPath == "" {
		return
	}
	f, err := os.Open(logPath)
	if err != nil {
		return
	}
	defer f.Close()
	lines, err := inspection.TailLines(f, n, inspection.DefaultMaxLineBytes)
	if err != nil || len(lines) == 0 {
		return
	}
	fmt.Fprintf(a.Stdout, "\nLog tail (last %d lines)\n", len(lines))
	for _, ln := range lines {
		fmt.Fprintf(a.Stdout, "  %s\n", ln.Text)
	}
}

// extractFindings streams retrieved logs and extracts heuristic error lines.
// Jobs are scanned concurrently: each log is independent and a run can hold
// dozens of multi-megabyte logs, so a serial scan is pure added latency. The
// same --concurrency bound as retrieval is used, because both compete for the
// same machine resources.
//
// By default only failed jobs are scanned: their logs carry the diagnostic value,
// while a green run's logs are often its largest and least interesting share.
// --findings all scans every retrieved log.
func (a *App) extractFindings(opt Options, results []retrieval.JobResult) map[int64][]inspection.Finding {
	out := make(map[int64][]inspection.Finding, len(results))
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		sem = make(chan struct{}, findingsParallelism(opt))
	)
	for _, res := range results {
		if !res.State.Retrieved() || res.Path == "" {
			continue
		}
		if opt.Findings != FindingsAll && !conclusionFailed(res.Job.Conclusion) {
			continue
		}
		wg.Add(1)
		go func(res retrieval.JobResult) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			f, err := os.Open(res.Path)
			if err != nil {
				return
			}
			fs, err := inspection.StreamErrors(f, 50, inspection.DefaultMaxLineBytes)
			f.Close()
			if err != nil || len(fs) == 0 {
				return
			}
			mu.Lock()
			out[res.Job.ID] = fs
			mu.Unlock()
		}(res)
	}
	wg.Wait()
	return out
}

// findingsParallelism returns a usable worker count for the findings scan.
func findingsParallelism(opt Options) int {
	n := opt.Concurrency
	if n <= 0 {
		n = 4
	}
	return n
}

// conclusionFailed reports whether a job's conclusion counts as a failure for
// the purpose of selecting logs to scan.
func conclusionFailed(conclusion string) bool {
	switch conclusion {
	case "failure", "timed_out", "startup_failure":
		return true
	default:
		return false
	}
}

func (a *App) writeReport(rep *report.Report, opt Options) int {
	switch opt.Format {
	case "json":
		data, err := rep.JSON()
		if err != nil {
			a.errorf("rnv: cannot render JSON: %v", err)
			return ExitFailure
		}
		a.Stdout.Write(data)
	case "llm":
		rep.WriteLLM(a.Stdout)
	default:
		rep.WriteText(a.Stdout, report.Style{Color: a.useColor(opt)})
	}
	return ExitOK
}

func (a *App) checkIncomplete(res *retrieval.Result) int {
	if res == nil || res.Status == retrieval.Complete {
		return ExitOK
	}
	a.errorf("rnv: incomplete retrieval: %s", res.Describe())
	return ExitIncomplete
}

func (a *App) checkConclusion(resolved discovery.Resolved, opt Options) int {
	if !opt.Check {
		return ExitOK
	}
	switch resolved.Selection.Run.Conclusion {
	case "success", "skipped", "neutral":
		return ExitOK
	}
	a.errorf("rnv: CI conclusion is %s (--check)", orUnknown(resolved.Selection.Run.Conclusion))
	return ExitFailure
}

func runNumberOf(run github.Run) int64 {
	if run.RunNumber != 0 {
		return run.RunNumber
	}
	return run.ID
}

func orUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return "unknown"
	}
	return s
}

func truncateText(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max == 1 {
		return string(runes[:1])
	}
	return string(runes[:max-1]) + "…"
}
