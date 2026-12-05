// Package cli implements Runventory's command line interface.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/0xA672/rnv/internal/cache"
	"github.com/0xA672/rnv/internal/discovery"
	"github.com/0xA672/rnv/internal/github"
	"github.com/0xA672/rnv/internal/inspection"
	"github.com/0xA672/rnv/internal/report"
	"github.com/0xA672/rnv/internal/retrieval"
)

// Exit codes. Retrieval success and CI success are separate concepts.
//
// ExitInterrupted follows the Unix convention of 128+SIGINT so scripts can tell
// a user interrupt apart from a genuine network or API failure.
const (
	ExitOK          = 0
	ExitFailure     = 1
	ExitUsage       = 2
	ExitAuth        = 3
	ExitUnavailable = 4
	ExitNetwork     = 5
	ExitIncomplete  = 6
	ExitInterrupted = 130
)

// App holds the injectable parts of the CLI.
type App struct {
	Stdout io.Writer
	Stderr io.Writer
	// IsTerminal reports whether a writer is a terminal (color support).
	IsTerminal func(io.Writer) bool
	// Getwd supplies the working directory used for git discovery.
	Getwd func() (string, error)
	// GitRunner runs git commands; nil uses the git executable.
	GitRunner discovery.GitRunner
	// TokenRunner resolves `gh auth token`; nil uses the real CLI.
	TokenRunner github.TokenRunner
	// HTTPClient overrides the API transport.
	HTTPClient *http.Client
	// Now overrides the clock.
	Now func() time.Time

	verbose      bool
	forceRefresh bool
	// jobsCachedAt is when the job metadata serving this run was cached. Zero
	// means it came from the network.
	jobsCachedAt time.Time
}

// New returns an App writing to stdout and stderr.
func New(stdout, stderr io.Writer) *App {
	return &App{
		Stdout:     stdout,
		Stderr:     stderr,
		IsTerminal: defaultIsTerminal,
		Getwd:      os.Getwd,
		Now:        time.Now,
	}
}

// Run executes a command line and returns the process exit code.
func Run(args []string, stdout, stderr io.Writer) int {
	return RunContext(context.Background(), args, stdout, stderr)
}

// RunContext executes a command line with a cancellable context.
func RunContext(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return New(stdout, stderr).RunContext(ctx, args)
}

// RunContext executes a parsed command line.
func (a *App) RunContext(ctx context.Context, args []string) int {
	opt, err := ParseArgs(args)
	if err != nil {
		a.errorf("rnv: %v", err)
		a.errorf("run `rnv --help` for usage")
		return ExitUsage
	}
	if opt.Help {
		fmt.Fprint(a.Stdout, Usage())
		return ExitOK
	}
	if opt.ShowVer {
		fmt.Fprintf(a.Stdout, "rnv %s\n", Version)
		return ExitOK
	}
	a.verbose = opt.Verbose
	a.forceRefresh = opt.Refresh

	if opt.Command == CommandCache {
		return a.runCache(opt)
	}

	if opt.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opt.Timeout)
		defer cancel()
	}

	store, err := a.openStore(opt)
	if err != nil {
		a.errorf("rnv: %v", err)
		return ExitFailure
	}

	creds := github.ResolveCredentials(ctx, opt.Token, a.tokenRunner())
	a.debugf("authentication source: %s", creds.Source)
	if creds.Token == "" {
		// Without a token the API allows 60 requests an hour, which usually
		// surfaces as a rate-limit (network) failure. Naming the real cause here
		// saves the user from chasing connectivity.
		a.errorf("rnv: no GitHub token found (set GH_TOKEN or GITHUB_TOKEN); " +
			"requests are unauthenticated and limited to 60 per hour")
	}

	client := a.newClient(opt, creds)
	dir, err := a.Getwd()
	if err != nil {
		a.errorf("rnv: cannot determine working directory: %v", err)
		return ExitFailure
	}

	resolved, err := discovery.Resolve(ctx, client, discovery.Request{
		Dir:          dir,
		RepoOverride: opt.Repo,
		Branch:       opt.Branch,
		Commit:       opt.Commit,
		Workflow:     opt.Workflow,
		Event:        opt.Event,
		Failed:       opt.Failed,
		RunID:        opt.RunID,
		Attempt:      opt.Attempt,
		Cache:        store,
	}, a.gitRunner())
	if err != nil {
		return a.fail(err)
	}
	a.debugf("selected run %d attempt %d (%s)", resolved.Selection.Run.ID, resolved.Selection.Run.Attempt, resolved.Selection.Reason)

	jobs, err := a.loadJobs(ctx, client, store, resolved)
	if err != nil {
		return a.fail(err)
	}
	if len(jobs) == 0 {
		a.errorf("rnv: run %d has no jobs", resolved.Selection.Run.ID)
		if !opt.NoLogs {
			return ExitUnavailable
		}
		// `--no-logs` asked for metadata only and there is none: the listing is
		// complete and empty, not a failed retrieval. Fall through to the
		// command so each format still emits a valid document (`"jobs": []`).
		switch opt.Command {
		case CommandShow:
			return a.cmdShow(ctx, opt, client, store, resolved, jobs)
		case CommandJobs:
			return a.cmdJobs(ctx, opt, client, store, resolved, jobs)
		default:
			return a.checkConclusion(resolved, opt)
		}
	}

	switch opt.Command {
	case CommandShow:
		return a.cmdShow(ctx, opt, client, store, resolved, jobs)
	case CommandJobs:
		return a.cmdJobs(ctx, opt, client, store, resolved, jobs)
	case CommandJob:
		return a.cmdJob(ctx, opt, client, store, resolved, jobs)
	case CommandLogs:
		return a.cmdLogs(ctx, opt, client, store, resolved, jobs)
	case CommandExport:
		return a.cmdExport(ctx, opt, client, store, resolved, jobs)
	default:
		a.errorf("rnv: unsupported command %q", opt.Command)
		return ExitUsage
	}
}

func (a *App) openStore(opt Options) (*cache.Store, error) {
	dir, err := cache.DefaultDir(opt.CacheDir)
	if err != nil {
		return nil, err
	}
	return cache.New(dir), nil
}

func (a *App) tokenRunner() github.TokenRunner {
	if a.TokenRunner != nil {
		return a.TokenRunner
	}
	// Only try the GitHub CLI when it is actually installed.
	if _, err := exec.LookPath("gh"); err != nil {
		return nil
	}
	return github.ExecTokenRunner
}

func (a *App) newClient(opt Options, creds github.Credentials) *github.Client {
	c := github.NewClient(creds.Token)
	if opt.BaseURL != "" {
		c.BaseURL = opt.BaseURL
	}
	if a.HTTPClient != nil {
		// An injected client's transport policy (including its timeout) belongs
		// to the injector, so it is used as-is.
		c.HTTP = a.HTTPClient
	} else if opt.Timeout > 0 {
		// --timeout sets the overall context deadline in RunContext, which
		// always fires at or before this per-request bound. Raising the
		// transport timeout still matters: the client default would otherwise
		// abort a single slow log download before the larger overall budget
		// could allow it to finish.
		c.HTTP.Timeout = opt.Timeout
	}
	c.Logf = func(format string, args ...any) { a.debugf(format, args...) }
	return c
}

func (a *App) gitRunner() discovery.GitRunner {
	if a.GitRunner != nil {
		return a.GitRunner
	}
	return execGit
}

func execGit(ctx context.Context, dir string, args ...string) (string, error) {
	full := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return string(out), fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(exitErr.Stderr)))
		}
		return string(out), fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return string(out), nil
}

// loadJobs returns job metadata, consulting the cache for completed runs.
func (a *App) loadJobs(ctx context.Context, c *github.Client, store *cache.Store, resolved discovery.Resolved) ([]github.Job, error) {
	run := resolved.Selection.Run
	if !a.refreshMostRecent() && run.Complete() {
		if jobs, cachedAt, ok, err := store.LoadJobsWithTime(resolved.Repo, run.ID, run.Attempt); err == nil && ok {
			a.debugf("using cached job metadata for run %d", run.ID)
			a.jobsCachedAt = cachedAt
			return jobs, nil
		} else if err != nil {
			// The store reports corruption deliberately; refetching is the right
			// recovery, but discarding the diagnosis leaves it invisible.
			a.debugf("cached job metadata unreadable, refetching: %v", err)
		}
	}
	jobs, err := c.ListJobs(ctx, resolved.Repo, run.ID, run.Attempt)
	if err != nil {
		return nil, err
	}
	if run.Complete() {
		// Only completed runs have final job metadata; the store enforces this
		// as well, so a future caller cannot bypass it.
		if err := store.SaveJobs(resolved.Repo, run, jobs); err != nil {
			a.debugf("could not cache job metadata: %v", err)
		}
	}
	return jobs, nil
}

func (a *App) refreshMostRecent() bool { return a.forceRefresh }

func (a *App) retrieve(ctx context.Context, opt Options, c *github.Client, store *cache.Store, resolved discovery.Resolved, jobs []github.Job) (*retrieval.Result, error) {
	return retrieval.Fetch(ctx, c, store, resolved.Repo, resolved.Selection.Run, jobs, retrieval.Options{
		Concurrency: opt.Concurrency,
		Refresh:     opt.Refresh,
		MaxLogBytes: opt.MaxLogBytes,
		Logf:        func(format string, args ...any) { a.debugf(format, args...) },
	})
}

// retrieveWithFindings retrieves logs and scans each one for findings as soon as
// it is committed, so the scan overlaps the remaining downloads instead of
// costing a second full pass over the logs afterwards.
func (a *App) retrieveWithFindings(ctx context.Context, opt Options, c *github.Client, store *cache.Store, resolved discovery.Resolved, jobs []github.Job) (*retrieval.Result, map[int64][]inspection.Finding, map[int64]int, error) {
	scan := newFindingsScan(ctx, opt)
	res, err := retrieval.Fetch(ctx, c, store, resolved.Repo, resolved.Selection.Run, jobs, retrieval.Options{
		Concurrency: opt.Concurrency,
		Refresh:     opt.Refresh,
		MaxLogBytes: opt.MaxLogBytes,
		Logf:        func(format string, args ...any) { a.debugf(format, args...) },
		OnResult:    scan.add,
	})
	// Wait even on failure, or the scheduler goroutines outlive the call.
	findings, truncated := scan.wait()
	if err != nil {
		return nil, nil, nil, err
	}
	return res, findings, truncated, nil
}

// buildReport assembles a report from retrieval results.
func (a *App) buildReport(resolved discovery.Resolved, jobs []github.Job, results []retrieval.JobResult, findings map[int64][]inspection.Finding, truncated map[int64]int) *report.Report {
	in := report.Input{
		Resolved:       resolved,
		Jobs:           jobs,
		Results:        results,
		Findings:       findings,
		TruncatedLines: truncated,
	}
	if a.Now != nil {
		in.Now = a.Now()
	}
	return report.Build(in)
}

func (a *App) fail(err error) int {
	code := exitCodeFor(err)
	a.errorf("rnv: %v", err)
	if errors.Is(err, discovery.ErrNoMatchingRun) {
		a.errorf("hint: the commit may not be pushed or CI did not run for it; try --branch, --workflow, --event, or pass a run ID")
	}
	if errors.Is(err, context.Canceled) {
		a.errorf("hint: operation cancelled")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		a.errorf("hint: raise --timeout for slow downloads")
	}
	return code
}

func exitCodeFor(err error) int {
	var ge *github.Error
	if errors.As(err, &ge) {
		switch ge.Kind {
		case github.KindAuth:
			return ExitAuth
		case github.KindNotFound:
			return ExitUnavailable
		case github.KindNetwork, github.KindRateLimit:
			return ExitNetwork
		default:
			return ExitFailure
		}
	}
	switch {
	case errors.Is(err, discovery.ErrNoMatchingRun), errors.Is(err, discovery.ErrNoMatchingJob):
		return ExitUnavailable
	case errors.Is(err, discovery.ErrAmbiguousRun):
		// Ambiguity is an environmental condition, not a bad invocation: the
		// requested run exists, it just cannot be singled out unambiguously.
		return ExitUnavailable
	case errors.Is(err, context.Canceled):
		// An interrupt is not a network failure, and scripts need to tell the
		// two apart.
		return ExitInterrupted
	case errors.Is(err, context.DeadlineExceeded):
		return ExitNetwork
	case errors.Is(err, discovery.ErrGitUnavailable):
		return ExitUsage
	case errors.Is(err, discovery.ErrNoGitHubRemote), errors.Is(err, discovery.ErrAmbiguousRepo):
		// Environmental, like ErrNoMatchingRun: the invocation was well formed,
		// the checkout just does not identify one repository.
		return ExitUnavailable
	default:
		return ExitFailure
	}
}

func (a *App) runCache(opt Options) int {
	dir, err := cache.DefaultDir(opt.CacheDir)
	if err != nil {
		a.errorf("rnv: %v", err)
		return ExitFailure
	}
	store := cache.New(dir)
	st := report.Style{Color: a.useColor(opt)}
	action := "info"
	if len(opt.Positional) > 0 {
		action = opt.Positional[0]
	}
	switch action {
	case "clear":
		if err := store.Clear(); err != nil {
			a.errorf("rnv: %v", err)
			return ExitFailure
		}
		fmt.Fprintf(a.Stdout, "%s at %s\n", st.Good("cleared cache"), dir)
		return ExitOK
	case "prune":
		res, err := store.Prune(cache.PruneOptions{MaxBytes: opt.MaxSize, MaxAge: opt.MaxAge})
		if err != nil {
			a.errorf("rnv: %v", err)
			return ExitFailure
		}
		fmt.Fprintf(a.Stdout, "%s at %s\n", st.Bold("pruned cache"), dir)
		fmt.Fprintf(a.Stdout, "runs:    %d removed (%d files, %s)\n", res.Runs, res.Files, humanBytes(res.Bytes))
		if res.Orphans > 0 {
			fmt.Fprintf(a.Stdout, "orphans: %d log bodies without a record (%s)\n", res.Orphans, humanBytes(res.OrphanBytes))
		}
		if res.Skipped > 0 {
			fmt.Fprintf(a.Stdout, "skipped: %d entr(ies) that could not be pruned\n", res.Skipped)
		}
		switch {
		case opt.MaxSize == 0 && opt.MaxAge == 0:
			fmt.Fprintf(a.Stdout, "%s\n", st.Dim("No bound given: no runs were evicted by age or size (orphan bodies are still swept)."))
		case res.Runs == 0:
			fmt.Fprintf(a.Stdout, "%s\n", st.Dim("Nothing to evict: the cache is already within the bound."))
		}
		return ExitOK
	default:
		info, err := store.Info()
		if err != nil {
			a.errorf("rnv: %v", err)
			return ExitFailure
		}
		fmt.Fprintf(a.Stdout, "%s %s\n", st.Bold("cache:"), info.Root)
		fmt.Fprintf(a.Stdout, "runs:  %d\n", info.Runs)
		fmt.Fprintf(a.Stdout, "files: %d\n", info.Files)
		fmt.Fprintf(a.Stdout, "size:  %s\n", humanBytes(info.Bytes))
		if info.Errors > 0 {
			fmt.Fprintf(a.Stdout, "unreadable: %d entr(ies) skipped\n", info.Errors)
		}
		printf := func(format string, args ...any) { fmt.Fprintf(a.Stdout, format, args...) }
		if info.Runs == 0 && info.Files == 0 {
			printf("\n%s\n", st.Dim("Nothing cached yet: run `rnv` to populate it."))
		} else {
			printf("\n%s\n", st.Dim("Reclaim space with `rnv cache prune --max-age 168h` or `--max-size <bytes>`."))
		}
		return ExitOK
	}
}

func (a *App) errorf(format string, args ...any) {
	fmt.Fprintf(a.Stderr, format+"\n", args...)
}

func (a *App) debugf(format string, args ...any) {
	if a.verbose {
		fmt.Fprintf(a.Stderr, "rnv: "+format+"\n", args...)
	}
}

// defaultIsTerminal reports whether w is a terminal. A character device is not
// necessarily one: /dev/null (NUL on Windows) is a character device too, and
// coloring a discarded stream is pure noise. Comparing identity rather than the
// name keeps this correct through symlinks and relative paths.
//
// This is a character-device heuristic, not a full isatty: a pty and a real
// console both report as character devices, which is what callers need.
// devNullInfo is resolved once: the device does not change during a run, and the
// terminal check runs for every colored line decision.
var (
	devNullOnce sync.Once
	devNullInfo os.FileInfo
	devNullErr  error
)

func devNullStat() (os.FileInfo, error) {
	devNullOnce.Do(func() { devNullInfo, devNullErr = os.Stat(os.DevNull) })
	return devNullInfo, devNullErr
}

func defaultIsTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	if devNull, err := devNullStat(); err == nil && os.SameFile(info, devNull) {
		return false
	}
	return true
}

// useColor reports whether ANSI color should be emitted.
func (a *App) useColor(opt Options) bool {
	if opt.NoColor || opt.Plain || opt.Format != FormatText {
		return false
	}
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	if a.IsTerminal == nil {
		return false
	}
	return a.IsTerminal(a.Stdout)
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
