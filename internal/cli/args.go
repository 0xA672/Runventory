package cli

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Version is the tool version reported by --version.
const Version = "0.1.0"

// Command identifies a CLI subcommand. Making this a named type means the
// valid set is discoverable from the type rather than from reading the
// parser, and a new command is added by extending the constants rather than
// by hunting for string comparisons in the dispatch.
type Command string

const (
	CommandShow   Command = "show"
	CommandJobs   Command = "jobs"
	CommandJob    Command = "job"
	CommandLogs   Command = "logs"
	CommandExport Command = "export"
	CommandCache  Command = "cache"
)

// Format is the output format for reports and summaries.
type Format string

const (
	FormatText Format = "text"
	FormatJSON Format = "json"
	FormatLLM  Format = "llm"
)

// FindingsScope controls which logs are scanned for heuristic error lines.
type FindingsScope string

const (
	// FindingsFailedOnly scans only failed jobs' logs (the default).
	FindingsFailedOnly FindingsScope = "failed"
	// FindingsAllJobs scans every retrieved log regardless of conclusion.
	FindingsAllJobs FindingsScope = "all"
)

// Options is the parsed command line.
type Options struct {
	Command    Command
	Positional []string

	RunID   int64
	Attempt int

	Repo     string
	Branch   string
	Commit   string
	Workflow string
	Event    string

	Failed bool
	Job    string

	Grep         string
	GrepRe       *regexp.Regexp
	// GrepLiteral is set when --grep has no metacharacters, so scanning can use
	// a byte search instead of the regexp engine.
	GrepLiteral  []byte
	ContextLines int
	Limit        int

	Stdout bool
	NoLogs bool

	Format Format
	Out    string
	Force  bool

	Refresh  bool
	Check    bool
	NoColor  bool
	Plain    bool
	Verbose  bool
	Help     bool
	ShowVer  bool
	Timeout  time.Duration
	CacheDir string
	Token    string
	BaseURL  string

	Concurrency int
	MaxLogBytes int64
	// MaxSize and MaxAge bound `cache prune`; zero disables that bound.
	MaxSize int64
	MaxAge  time.Duration
	// Findings selects which logs are scanned for heuristic findings:
	// FindingsFailedOnly (the default) or FindingsAllJobs.
	Findings FindingsScope

	// seen records the flags given explicitly, so per-command validation can
	// tell "not specified" from "specified with a zero value".
	seen map[string]bool
}

// --findings values: which retrieved logs are scanned for error lines.
// These aliases keep existing call sites compiling while the typed constants
// above are the canonical names.
const (
	FindingsFailed = string(FindingsFailedOnly)
	FindingsAll    = string(FindingsAllJobs)
)

var boolFlags = map[string]bool{
	"failed":   true,
	"refresh":  true,
	"force":    true,
	"stdout":   true,
	"no-color": true,
	"plain":    true,
	"no-logs":  true,
	"check":    true,
	"verbose":  true,
	"help":     true,
	"version":  true,
}

var valueFlags = map[string]bool{
	"repo":          true,
	"branch":        true,
	"commit":        true,
	"workflow":      true,
	"event":         true,
	"job":           true,
	"grep":          true,
	"context":       true,
	"limit":         true,
	"attempt":       true,
	"format":        true,
	"out":           true,
	"output":        true,
	"timeout":       true,
	"cache-dir":     true,
	"token":         true,
	"base-url":      true,
	"concurrency":   true,
	"max-log-bytes": true,
	"findings":      true,
	"max-size":      true,
	"max-age":       true,
}

var commands = map[string]bool{
	"show":   true,
	"jobs":   true,
	"job":    true,
	"logs":   true,
	"export": true,
	"cache":  true,
}

// ParseArgs parses command-line arguments. Flags and positionals may be
// interleaved; "--" ends flag parsing.
func ParseArgs(args []string) (Options, error) {
	opt := Options{
		Timeout:     120 * time.Second,
		Concurrency: 4,
		MaxLogBytes: 256 << 20,
		Findings:    FindingsFailedOnly,
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			opt.Positional = append(opt.Positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "--") {
			name := strings.TrimPrefix(a, "--")
			val := ""
			hasVal := false
			if eq := strings.IndexByte(name, '='); eq >= 0 {
				name, val, hasVal = name[:eq], name[eq+1:], true
			}
			switch {
			case boolFlags[name]:
				b := true
				if hasVal {
					parsed, err := strconv.ParseBool(val)
					if err != nil {
						return opt, fmt.Errorf("flag --%s expects true or false, got %q", name, val)
					}
					b = parsed
				}
				if err := setBool(&opt, name, b); err != nil {
					return opt, err
				}
				opt.mark(name)
			case valueFlags[name]:
				if !hasVal {
					if i+1 >= len(args) {
						return opt, fmt.Errorf("flag --%s needs a value", name)
					}
					i++
					val = args[i]
				}
				if val == "" {
					// Both `--flag=` and `--flag ""` must be rejected. An empty
					// value either clears a setting whose default then silently
					// applies (`--out`), or (for --grep) selects raw-log output
					// instead of a search, which is a mode change rather than a
					// pattern that matches every line.
					return opt, fmt.Errorf("flag --%s needs a non-empty value", name)
				}
				if err := setValue(&opt, name, val); err != nil {
					return opt, err
				}
				opt.mark(name)
			default:
				return opt, fmt.Errorf("unknown flag --%s", name)
			}
			continue
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			switch {
			case a == "-h":
				opt.Help = true
			case a == "-o":
				if i+1 >= len(args) {
					return opt, fmt.Errorf("flag -o needs a value")
				}
				i++
				opt.Out = args[i]
				opt.mark("out")
			case strings.HasPrefix(a, "-o="):
				val := strings.TrimPrefix(a, "-o=")
				if val == "" {
					return opt, fmt.Errorf("flag -o needs a value")
				}
				opt.Out = val
				opt.mark("out")
			case strings.HasPrefix(a, "-o") && len(a) > 2:
				// Attached form, symmetric with --out=PATH: -olog.txt.
				opt.Out = a[2:]
				opt.mark("out")
			default:
				return opt, fmt.Errorf("unknown flag %s", a)
			}
			continue
		}
		if commands[a] && opt.Command == "" {
			opt.Command = Command(a)
			continue
		}
		opt.Positional = append(opt.Positional, a)
	}
	if err := opt.normalize(); err != nil {
		return opt, err
	}
	return opt, nil
}

// mark records that a flag was given explicitly.
func (o *Options) mark(name string) {
	if name == "output" {
		name = "out" // alias for --out
	}
	if o.seen == nil {
		o.seen = map[string]bool{}
	}
	o.seen[name] = true
}

// maxContextLines bounds --context. The streaming filter keeps that many lines
// before each match, so an unbounded value is a memory request, not a display
// preference; no real log inspection needs more than this.
const maxContextLines = 1000

// commandOnlyFlags maps each command-specific flag to the commands that honour
// it; every other flag is global. Silently ignoring a flag the command cannot
// use turns a misused invocation into a successful exit, which is exactly what
// script authors cannot afford.
var commandOnlyFlags = []struct {
	name    string
	applies []Command
}{
	{"job", []Command{CommandLogs, CommandExport, CommandJob}},
	{"grep", []Command{CommandLogs}},
	{"context", []Command{CommandLogs}},
	{"limit", []Command{CommandLogs}},
	{"stdout", []Command{CommandLogs}},
	{"out", []Command{CommandExport}},
	{"force", []Command{CommandExport}},
	{"no-logs", []Command{CommandShow}},
	{"findings", []Command{CommandShow, CommandJob, CommandExport}},
	{"max-size", []Command{CommandCache}},
	{"max-age", []Command{CommandCache}},
}

// validateFlags rejects command-specific flags given to a command that cannot
// act on them.
func (o *Options) validateFlags() error {
	for _, f := range commandOnlyFlags {
		if !o.seen[f.name] {
			continue
		}
		applies := false
		labels := make([]string, 0, len(f.applies))
		for _, cmd := range f.applies {
			labels = append(labels, string(cmd))
			if cmd == o.Command {
				applies = true
			}
		}
		if !applies {
			return fmt.Errorf("--%s does not apply to %q; it applies to: %s",
				f.name, o.Command, strings.Join(labels, ", "))
		}
	}
	return nil
}

func setBool(opt *Options, name string, v bool) error {
	switch name {
	case "failed":
		opt.Failed = v
	case "refresh":
		opt.Refresh = v
	case "force":
		opt.Force = v
	case "stdout":
		opt.Stdout = v
	case "no-color":
		opt.NoColor = v
	case "plain":
		opt.Plain = v
	case "no-logs":
		opt.NoLogs = v
	case "check":
		opt.Check = v
	case "verbose":
		opt.Verbose = v
	case "help":
		opt.Help = v
	case "version":
		opt.ShowVer = v
	default:
		return fmt.Errorf("unknown flag --%s", name)
	}
	return nil
}

func setValue(opt *Options, name, val string) error {
	switch name {
	case "repo":
		opt.Repo = val
	case "branch":
		opt.Branch = val
	case "commit":
		opt.Commit = val
	case "workflow":
		opt.Workflow = val
	case "event":
		opt.Event = val
	case "job":
		opt.Job = val
	case "grep":
		opt.Grep = val
	case "context":
		n, err := strconv.Atoi(val)
		if err != nil || n < 0 {
			return fmt.Errorf("--context expects a non-negative integer, got %q", val)
		}
		if n > maxContextLines {
			return fmt.Errorf("--context is limited to %d lines, got %d", maxContextLines, n)
		}
		opt.ContextLines = n
	case "limit":
		n, err := strconv.Atoi(val)
		if err != nil || n < 0 {
			return fmt.Errorf("--limit expects a non-negative integer, got %q", val)
		}
		opt.Limit = n
	case "attempt":
		n, err := strconv.Atoi(val)
		if err != nil || n < 1 {
			return fmt.Errorf("--attempt expects a positive integer, got %q", val)
		}
		opt.Attempt = n
	case "format":
		opt.Format = Format(strings.ToLower(val))
	case "out", "output":
		opt.Out = val
	case "findings":
		v := strings.ToLower(val)
		if v != string(FindingsAllJobs) && v != string(FindingsFailedOnly) {
			return fmt.Errorf("--findings expects %q or %q, got %q", FindingsFailedOnly, FindingsAllJobs, val)
		}
		opt.Findings = FindingsScope(v)
	case "max-size":
		n, err := strconv.ParseInt(val, 10, 64)
		if err != nil || n < 0 {
			return fmt.Errorf("--max-size expects a non-negative byte count, got %q", val)
		}
		opt.MaxSize = n
	case "max-age":
		d, err := time.ParseDuration(val)
		if err != nil || d <= 0 {
			return fmt.Errorf("--max-age expects a duration such as 24h, got %q", val)
		}
		opt.MaxAge = d
	case "timeout":
		d, err := parseDuration(val)
		if err != nil {
			return err
		}
		opt.Timeout = d
	case "cache-dir":
		opt.CacheDir = val
	case "token":
		opt.Token = val
	case "base-url":
		opt.BaseURL = strings.TrimRight(val, "/")
	case "concurrency":
		n, err := strconv.Atoi(val)
		if err != nil || n < 1 || n > 8 {
			return fmt.Errorf("--concurrency expects an integer from 1 to 8, got %q", val)
		}
		opt.Concurrency = n
	case "max-log-bytes":
		n, err := strconv.ParseInt(val, 10, 64)
		if err != nil || n <= 0 {
			return fmt.Errorf("--max-log-bytes expects a positive integer, got %q", val)
		}
		opt.MaxLogBytes = n
	default:
		return fmt.Errorf("unknown flag --%s", name)
	}
	return nil
}

func parseDuration(v string) (time.Duration, error) {
	if secs, err := strconv.Atoi(v); err == nil {
		if secs <= 0 {
			return 0, fmt.Errorf("--timeout expects a positive duration, got %q", v)
		}
		return time.Duration(secs) * time.Second, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("--timeout expects a duration such as 90s or 5m, got %q", v)
	}
	return d, nil
}

func (o *Options) normalize() error {
	if o.Command == "" {
		o.Command = CommandShow
	}
	if !commands[string(o.Command)] {
		return fmt.Errorf("unknown command %q", o.Command)
	}
	if o.Format == "" {
		o.Format = FormatText
	}
	switch o.Format {
	case FormatText, FormatJSON, FormatLLM:
	default:
		return fmt.Errorf("--format must be text, json or llm, got %q", o.Format)
	}

	pos := o.Positional
	switch o.Command {
	case CommandShow:
		if len(pos) > 0 {
			if o.RunID != 0 {
				return fmt.Errorf("run ID given twice")
			}
			id, err := strconv.ParseInt(pos[0], 10, 64)
			if err != nil || id <= 0 {
				return fmt.Errorf("invalid run ID %q (expected a positive number)", pos[0])
			}
			o.RunID = id
			pos = pos[1:]
		}
		if len(pos) > 0 {
			return fmt.Errorf("unexpected argument %q", pos[0])
		}
	case CommandJob:
		if len(pos) > 0 {
			if o.Job != "" {
				return fmt.Errorf("job given twice")
			}
			o.Job = pos[0]
			pos = pos[1:]
		}
		if o.Job == "" {
			return fmt.Errorf("job requires a name or ID: rnv job test-windows")
		}
		if len(pos) > 0 {
			return fmt.Errorf("unexpected argument %q", pos[0])
		}
	case CommandJobs, CommandLogs, CommandExport:
		if len(pos) > 0 {
			return fmt.Errorf("unexpected argument %q", pos[0])
		}
	case CommandCache:
		if len(pos) > 1 {
			return fmt.Errorf("cache takes at most one action (info, clear or prune)")
		}
		if len(pos) == 1 {
			switch pos[0] {
			case "info", "clear", "prune":
			default:
				return fmt.Errorf("unknown cache action %q (expected info, clear or prune)", pos[0])
			}
			o.Positional = pos
		} else {
			o.Positional = []string{"info"}
		}
		if o.Positional[0] != "prune" {
			if o.seen["max-size"] || o.seen["max-age"] {
				return fmt.Errorf("--max-size and --max-age only apply to `cache prune`")
			}
		}
	}

	if o.Grep != "" {
		re, err := regexp.Compile(o.Grep)
		if err != nil {
			return fmt.Errorf("invalid --grep pattern: %w", err)
		}
		o.GrepRe = re
		// QuoteMeta is identity exactly when the pattern has no metacharacters,
		// so the byte search is a provable substitute for the regexp.
		if regexp.QuoteMeta(o.Grep) == o.Grep {
			o.GrepLiteral = []byte(o.Grep)
		}
	}
	if o.Command == CommandExport && o.Out == "" {
		o.Out = "ci-report"
	}
	if o.Command == CommandLogs && o.Format != FormatText {
		return fmt.Errorf("logs supports text output only")
	}
	if o.Plain {
		o.NoColor = true
	}
	if err := o.validateFlags(); err != nil {
		return err
	}
	return nil
}

// Usage returns the help text.
func Usage() string {
	return `Runventory (rnv) — retrieve, inspect and preserve CI run logs.

Usage:
  rnv [flags]                 Inspect the most relevant workflow run
  rnv <run-id>                Inspect a specific run
  rnv jobs                    List jobs of the selected run
  rnv job <name|id>           Inspect one job
  rnv logs [flags]            Print retrieved job logs
  rnv export [flags]          Write a complete report directory
  rnv cache [info|clear]      Inspect or clear the local cache

Examples:
  rnv                                   Summarize the latest run on this branch
  rnv 12345678                          Summarize a specific run
  rnv jobs --failed                     List only the jobs that failed
  rnv logs --failed --limit 200         Read failing logs, capped at 200 lines
  rnv logs --grep "error|timeout"       Search every log for either word
  rnv export -o /tmp/ci --format llm    Save a report and print it as LLM evidence
  rnv cache prune --max-age 168h        Drop runs untouched for a week

Selection:
  --repo owner/name      Repository override (default: detected from git)
  --branch <name>        Restrict to a branch (default: current branch)
  --commit <rev>         Restrict to a commit (default: HEAD)
  --workflow <name|file> Restrict to a workflow
  --event <event>        Restrict to an event, e.g. push or pull_request
  --failed               Select the latest failed run / failed jobs
  --attempt <n>          Select a workflow attempt (default: latest)
  --refresh              Ignore cached metadata and logs

Inspection:
  --job <name|id>        Restrict to one job
  --grep <pattern>       Search log contents line by line (RE2 syntax)
  --context <n>          Lines of context around --grep matches (0-1000)
  --limit <n>            Cap printed lines, 0 meaning no cap (truncation is reported)

Output:
  --format text|json|llm Output format for show, jobs and export summaries:
                         text is a human summary, json is a machine document on
                         stdout, llm is the full report on stdout with the file
                         summary on stderr
  --no-color, --plain    Disable color
  --stdout               Request stdout explicitly; logs already writes there
  --no-logs              Fetch metadata only (show)
  --check                Exit non-zero when the CI conclusion is unsuccessful
  --verbose              Log retrieval and cache decisions to stderr

Export:
  -o, --out <path>       Target directory (default: ci-report) or .log file
  --force                Replace an existing export target

Cache:
  rnv cache info         Summarize the cache
  rnv cache clear        Remove every cached entry
  rnv cache prune        Evict oldest runs and drop orphaned log bodies
  --max-size <bytes>     Reduce the cache to this size, oldest first
  --max-age <duration>   Remove runs not touched for this long, e.g. 168h

Network:
  --timeout <duration>   Overall deadline for the whole command, e.g. 90s or 10m
                         (default 120s; raise it for slow log downloads). It
                         also caps a single request, so a slow download is not
                         cut short at the transport default.
  --concurrency <n>      Parallel log downloads, 1-8 (default 4)
  --max-log-bytes <n>    Cap on one log, both downloaded and extracted
                         (default 268435456, i.e. 256 MiB)
  --findings <scope>     Which logs are scanned for error lines: failed
                         (default) or all (show, job, export)
  --base-url <url>       GitHub API base URL (default https://api.github.com)
  --token <token>        GitHub token (prefer GH_TOKEN or GITHUB_TOKEN)
  --cache-dir <path>     Cache directory override

Flags that only apply to one command are rejected elsewhere rather than ignored.

Environment:
  GH_TOKEN, GITHUB_TOKEN   GitHub token (gh auth token is used as a fallback)
  RNV_CACHE_DIR            Cache directory (default: OS user cache dir)
  NO_COLOR                 Disable color

Exit codes:
  0 success   1 operational failure   2 invalid arguments   3 authentication
  4 run or logs unavailable            5 network or API       6 incomplete retrieval
  130 interrupted (Ctrl-C)
`
}
