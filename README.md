# Runventory (`rnv`)

**Retrieve. Inspect. Preserve.**

Runventory is a small command-line tool for retrieving, inspecting and preserving CI
execution logs. It removes the navigation between *something failed* and *here is what
happened*, and it keeps the original logs intact for later investigation or for AI agents.

The initial provider is GitHub Actions. The implementation uses the GitHub REST API
directly; the GitHub CLI is **not** a runtime dependency.

---

## Install

Requirements: Go 1.22+. `rnv` runs entirely from the Go standard library, so a single
`go install` is all you need.

```bash
# Install into $GOBIN (default: $HOME/go/bin) and add it to your PATH
go install github.com/0xA672/rnv/cmd/rnv@latest

# Or build a binary directly (go.mod pins the version, so @latest is equivalent)
go build -o rnv github.com/0xA672/rnv/cmd/rnv
```

Verify:

```bash
# Verify
rnv --version
rnv --help
```

### Your first run

```bash
# Public repos: nothing else to do — just run
rnv
rnv --failed

# Private repos: wire up a token from the GitHub CLI you already use (one line)
export GH_TOKEN=$(gh auth token)
rnv --failed
```

Public repositories work with **no token at all**. For private ones, `GH_TOKEN` is
enough — `rnv` reads it automatically (full priority: `--token` > `GH_TOKEN` >
`GITHUB_TOKEN` > `gh auth token`). Make it permanent by adding the export to your
shell rc or CI environment.


> **Windows:** the binary is named `rnv.exe`.
>
> **No release assets yet.** `@latest` resolves the module, not a tag — install from a
> pseudo-version once you tag releases (`git tag v0.1.0`, then `@v0.1.0` works).

Other options:

- **From a checkout:** `git clone https://github.com/0xA672/Runventory && cd Runventory && go build ./cmd/rnv`
- **No Go at all:** grab a prebuilt binary from an organization that mirrors one, or
  build on CI (`go build -o rnv ./cmd/rnv` takes seconds — it is stdlib only).

Dependencies: `git` is required for run discovery (it resolves the current branch/commit).
`gh` is optional — only used as a last-resort token source. Public repos work with no
token at all.

---

## Build

```bash
go build ./cmd/rnv        # produces ./rnv (rnv.exe on Windows)
go test ./...
```

No third-party dependencies: everything is Go standard library.

---

## Quick start

```bash
# Inspect the most relevant run for the current branch and commit
rnv

# Inspect the latest failed run
rnv --failed

# Inspect a specific run (and a specific attempt)
rnv 123456789
rnv 123456789 --attempt 2

# List jobs, inspect one job
rnv jobs
rnv job test-windows

# Print logs, search them, filter failures
rnv logs
rnv logs --failed
rnv logs --job test-windows
rnv logs --grep 'error' --context 10

# Write a complete report
rnv export
rnv export --failed -o ./failure-report/
rnv export --job test-windows -o ./windows.log
rnv export --refresh --force

# Structured output
rnv --format json
rnv --format llm
```

Flags may appear before or after the command (`rnv logs --failed` and
`rnv --failed logs` are equivalent). `--` ends flag parsing.

---

## Run discovery

Without a run ID, selection works like this:

1. Resolve the repository: `--repo` wins, otherwise remotes are inspected with the
   preference order `origin`, `upstream`, then a single GitHub remote. Several distinct
   GitHub remotes without `origin`/`upstream` is an error, not a guess — `origin` is
   not assumed to be the intended repository.
2. Resolve the target commit: `--commit` (any git revision), otherwise the current
   `HEAD` of the working directory.
3. Fetch candidate workflow runs from GitHub (`head_sha`, `branch`, `event`).
   Listing is shaped to keep the common case to one request: the first page asks
   for 30 runs, which is what a commit- or branch-scoped query needs. If more are
   required, pages are either walked in `Link` order or — when `total_count`
   makes the page count exact — fetched concurrently and reassembled in page
   order. No page is ever requested speculatively.
4. Filter locally by branch, event, workflow (name, file name, or path) and commit.
   A commit matches only itself; short SHAs match the full SHA as a prefix.
5. Prefer the most recent run by `created_at`.
6. If two runs remain equally recent, `rnv` refuses to guess and lists the candidates
   with their IDs.

The selected run never comes from a different branch or commit than requested. If the
current commit has no run, `rnv` reports that instead of showing an unrelated run.

`--failed` means “restrict to failures”. It selects the latest *failed* run when
choosing a run, and failed jobs when a command selects jobs (`logs`, `export`, `jobs`).
`rnv` without `--failed` still reports the failure conclusion and failed steps.

Attempts are first-class: `--attempt N` selects one attempt, and metadata, jobs and
logs are all scoped to that attempt. Logs from different attempts are never mixed.

---

## Authentication

Resolution order:

1. `--token`
2. `GH_TOKEN`
3. `GITHUB_TOKEN`
4. `gh auth token` — only when `gh` is installed (optional, last resort)

Unauthenticated access works for public repositories (see also *Install* above).
Tokens are never printed, never
written into reports or logs, and are dropped when a log download redirects to a
different host. Authentication failures report the source that was used and how to fix
it (exit code 3).

---

## Retrieval semantics

Logs are fetched per job from the job log endpoint, following redirects to short-lived
download URLs. Responses that are ZIP archives are unpacked with strict entry validation.

Archive entry handling is deterministic and documented: entries are concatenated in
archive order, and a single newline is inserted only when the previous entry does not
already end with one. Nothing else is rewritten — no headers, no line removal, no
whitespace changes — so a single-entry archive (the normal GitHub case) is stored exactly
as provided.

Log content is streamed to its final cache file in one pass. Memory use is independent of
log size, and `--max-log-bytes` is enforced on the *extracted* content as well as on the
downloaded payload, so a small archive that expands past the cap is rejected rather than
materialized.

Every job gets an independent retrieval state:

| State | Meaning |
|---|---|
| `complete` | the full available log was retrieved |
| `partial` | retrieval succeeded but content may be incomplete (e.g. job still running) |
| `missing` | the server has no log (expired retention or none produced) |
| `failed` | retrieval was attempted and failed (network, size cap, unsafe archive) |

The report's overall status is `complete` when every job is complete, `partial` when at
least one log was retrieved, and `failed` when none were. This is tracked separately from
the CI conclusion: a failed CI run with complete logs is a complete retrieval.

Other rules:

- An empty log is a successful retrieval of empty content (`0` lines), not a failure.
- An unsuccessful download is never treated as an empty log.
- A file that cannot be fully retrieved is reported by name and reason.
- Downloads and extracted content are streamed to disk, bounded by `--max-log-bytes`
  (default 256 MiB) at both stages.
- Bounded concurrency (`--concurrency`, 1–8, default 4) for both log downloads and the
  export worker pool, plus bounded retries; server `Retry-After` / `X-RateLimit-Reset`
  guidance is respected, but a wait longer than the cap becomes a rate-limit error instead
  of hanging.
- Only a `complete` cache record counts as a cache hit; partial, missing, failed and
  unknown states are fetched again.
- One job's failure never aborts the others: download errors, store errors and unsafe
  archives are recorded per job.

---

## Output

- Terminal summaries, `--format json` and `--format llm` go to **stdout**.
- Progress, warnings, truncation notices and diagnostics go to **stderr**, so stdout
  stays pipeable.
- Color is used only on a terminal, is disabled by `--no-color`, `--plain` or `NO_COLOR`,
  and never carries meaning on its own: every status has a textual label (`PASS`, `FAIL`,
  `SKIP`, `CANCEL`, `RUN`, `QUEUE`, …).
- `--grep` uses RE2 syntax via Go's regexp package. Matches are prefixed
  `job:line:`, context lines `job:line-`.
- `--limit N` caps printed lines. Truncation is always announced on stderr with the
  number of lines shown, the total and the full log location. Filtered output never
  replaces the preserved log.
- `--context N` is bounded at 1000 lines. It sizes the per-match sample held in memory, so
  an unbounded value would be a memory request rather than a display preference.
- A retrieved log with no content prints nothing on stdout and says so on stderr, so an
  empty job is distinguishable from a silent failure.

---

## Report layout

```text
ci-report/
├── summary.md      derived: human summary
├── metadata.json   derived: versioned structured metadata
├── full.log        derived: concatenation with per-job headers
└── jobs/
    ├── test-linux.log    verbatim download
    ├── test-windows.log  verbatim download
    └── clippy.log        verbatim download
```

`metadata.json` is versioned (`"schema_version": 1`) and distinguishes retrieval status
from conclusion:

```json
{
  "schema_version": 1,
  "repository": "owner/project",
  "run_id": 123456,
  "attempt": 1,
  "commit": "abc1234…",
  "conclusion": "failure",
  "retrieval": { "status": "complete", "retrieved_jobs": 3, "total_jobs": 3 },
  "jobs": [
    {
      "name": "test-windows",
      "conclusion": "failure",
      "log_status": "complete",
      "log_file": "jobs/test-windows.log"
    }
  ]
}
```

Export rules:

- Files under `jobs/` are the authoritative evidence and are never rewritten. They are
  written from a stream, so exporting a large run does not buffer logs in memory.
- `summary.md`, `metadata.json` and `full.log` are derived and say so; `full.log` is
  streamed from the exported job files rather than built in memory.
- Job names are slugified to safe file names; suffix collisions are resolved by probing
  the used-name set, so two jobs can never share a file.
- `metadata.json` never references a log file that was not written: if a log cannot be
  read while exporting, its `log_file` and finding sources are removed and the job is
  reported as unavailable.
- The whole directory is assembled in a sibling temporary directory, `metadata.json` is
  written last, and the result is moved into place with a single rename, so an
  interrupted export never looks complete. Abandoned staging directories older than
  24 hours are swept on the next export.
- An existing target is refused unless `--force` is given. Replacement renames the old
  report aside first, then moves the new one in, and always refuses targets that are the
  working directory, its ancestors, a filesystem root, or a protected path such as the
  cache directory.
- `rnv export --job <name> -o path.log` writes a single raw log; without the `.log`
  suffix it writes a directory. Missing parent directories are created.
- Exported files are created `0600` and directories `0700`.

---

## Inspection

- Failed jobs and steps are always identified from run metadata.
- Findings are heuristics (GitHub annotations, compiler/test/make/npm/panic patterns,
  non-zero exits, timeouts). They are labeled *heuristic, not exhaustive*, carry a line
  number, and reference their source log file. They are a convenience, never a diagnosis.
- `rnv job <name>` prints metadata, steps, findings and a labeled log tail.

---

## Cache

Default location: the OS user cache directory (`%LocalAppData%\rnv` on Windows,
`~/.cache/rnv` on Linux, `~/Library/Caches/rnv` on macOS). Override with
`RNV_CACHE_DIR` or `--cache-dir`.

```text
<cache>/v3/<owner>/<repo>/<run-id>-<attempt>/
├── run.json
├── jobs.json
└── jobs/<job-id>.log + <job-id>.json
```

Alongside the run tree sit three auxiliary entries: `v3/index.json` (a run-size snapshot
that `prune` and `info` use as an accelerator), `trash/` (run directories a prune has
detached but not yet deleted) and `tmp/` (in-flight download staging). The index is only
trusted when its path set matches the run directories actually on disk; otherwise the
cache is walked.

- Run and job metadata is cached only for completed runs, so in-progress data is never
  stale.
- Logs are cached per job and per attempt. Cache hits read only the record and check that
  the body exists, so a hit never loads the log into memory.
- `--refresh` bypasses caches and re-downloads.
- Negative results (missing/failed logs) are not cached, so they are retried next time.
- Cache files are `0600` and directories `0700`, matching the sensitivity of CI logs.
- `rnv cache info` prints location, run count, file count and size. The size includes
  `trash/` and `tmp/`, so it matches what the disk holds even after a failed deletion.
- `rnv cache prune` evicts the oldest runs to satisfy `--max-size` / `--max-age`, drops
  log bodies that have no record, and clears staging entries once they are provably
  abandoned (`trash/` after an hour, `tmp/` after a day). Without a bound it only sweeps.
- `rnv cache clear` removes only `<cache>/v3` (plus the staging directories), and refuses
  to run when the cache directory is a filesystem root or contains the working directory.
- Path components are case-folded, keep Unicode letters and digits, and gain a short
  digest suffix whenever the transform is lossy or the name would exceed the component
  limit, so a user-supplied `--repo Owner/Repo` finds the entries written under the API's
  canonical casing and no two distinct names can share a directory. Windows device names
  (`NUL`, `CON`, `COM1`, …) are prefixed rather than used. Bumping the layout version
  invalidates entries written by an older layout.

---

## Known limitations

- Content hashes are not stored yet, so refresh cannot skip unchanged downloads and
  integrity cannot be verified offline.
- Export log reads and writes overlap with bounded concurrency; `full.log` assembly is
  serial by construction because it concatenates in report order.
- Directory replacement is atomic at the rename boundary but not crash-atomic: a power
  loss can leave a staging directory (swept later) and, on Windows, a brief window where
  the target is absent. Directory fsync is best effort and unsupported on Windows.
- `--grep`, findings extraction and `job`'s log tail stream: they read the selected log
  incrementally and hold only the context window, so their memory does not grow with log
  size. A single line longer than 1 MiB is matched on its prefix and reported; patterns
  match within one line, which is also how matches are reported (`job:line:`).

---

## Performance

The hot paths are streaming scans, and they are built to stay that way:

- **Findings extraction** runs on every retrieved log. Lines are scanned as bytes
  (no per-line string allocation) and passed through an Aho–Corasick prefilter
  built from the pattern set: a line that cannot match any pattern costs one
  allocation-free pass with no regular expression evaluation. On a synthetic
  16 MiB CI log this is ~400 MB/s at ~230 allocations per scan, against ~5 MB/s
  and ~324,000 allocations for a naive per-pattern scan. The prefilter's needle
  set is verified to be a superset of what every pattern needs
  (`TestGateNeverSuppressesAMatch`, `TestGateNeverSuppressesAnyMatch`), so it
  changes throughput only, never findings.
- **`--grep` / `--limit`** scan bytes as well and convert a line to a string only
  when that line can still reach the output; `--limit` on a clean log allocates
  only for the lines it prints.
- **`job`'s log tail** reads backward from the end in bounded chunks, so its cost
  scales with the tail, not the log.
- **Log retrieval** opens the downloaded payload once for the common plain-log
  case: the ZIP decision is made from the bytes the download already streamed
  rather than by re-opening and re-reading the temporary file.
- **Metadata listing** (runs and jobs) returns in page order whether pages are
  walked serially or fetched concurrently.
- **`--grep` pattern shapes** are recognized rather than guessed at: a pattern that is
  nothing but a top-level alternation of plain literals (`error|fail|panic|timeout`) is
  matched by vectorized byte search instead of the engine, and a pattern with a literal
  prefix gets a byte-search fast reject before the engine runs. Both are derived
  structurally from the parsed regexp (`regexp/syntax`), so anything with a group, anchor,
  class, quantifier or case-fold flag stays with the engine. Tests cross-check both paths
  against `regexp` line by line, so they change throughput only.
- **Log-sized copies** share one pooled 256 KiB buffer instead of allocating per job or
  per archive entry, and `metadata.json` is streamed through the JSON encoder into its
  staging file rather than marshaled whole.
- **`cache info` / `cache prune`** answer from the run snapshot when it matches the run
  directories on disk, falling back to a walk otherwise.
- `go test ./internal/inspection -bench .` exercises these paths.

---

## Exit codes

| Code | Meaning |
|---|---|
| 0 | operation completed successfully |
| 1 | general operational failure |
| 2 | invalid arguments or configuration |
| 3 | authentication or authorization failure |
| 4 | run or logs unavailable |
| 5 | network or API failure (including rate limits) |
| 6 | incomplete retrieval |
| 130 | interrupted by SIGINT (Ctrl-C), following the Unix 128+signal convention |

A successfully retrieved failed CI run exits `0`. Use `--check` to exit `1` when the CI
conclusion is unsuccessful. Retrieval incompleteness (6) is reported ahead of `--check`.

---

## Security

- CI logs are untrusted data: `rnv` displays and stores them, and never executes
  downloaded scripts or binaries.
- Nothing is uploaded anywhere.
- Archive entries are validated against absolute paths, drive letters, `..` traversal,
  symlinks, entry counts and size caps.
- Tokens are not printed and not included in reports; diagnostics avoid leaking private
  repository details beyond the repository you asked about.
- Exported logs may contain secrets echoed by CI. Treat report directories as sensitive.

---

## Architecture

| Package | Responsibility |
|---|---|
| `cmd/rnv` | entry point, signal handling |
| `internal/cli` | argument parsing, command dispatch, exit codes |
| `internal/github` | REST client, credentials, pagination, retries, log download |
| `internal/lifecycle` | run, job and step states and conclusions (the execution state machine) |
| `internal/discovery` | remote parsing, git context, run and job selection |
| `internal/retrieval` | log acquisition, ZIP handling, completeness tracking |
| `internal/archive` | defensive ZIP reading |
| `internal/inspection` | grep/context filtering, heuristic error extraction |
| `internal/report` | terminal, JSON, Markdown and LLM output, export |
| `internal/cache` | deterministic local cache |
| `internal/fsutil` | atomic writes, directory statistics |

---

## State machines

Runventory models several concepts as explicit state machines. Centralising the
vocabulary means a new value from GitHub's API is handled in one place rather
than in the dozen sites that previously compared raw strings.

### Execution lifecycle (`internal/lifecycle`)

GitHub Actions models execution as two independent axes:

| Axis | Type | Values |
|---|---|---|
| Phase | `lifecycle.Status` | `queued`, `in_progress`, `completed`, `waiting`, `pending`, `requested` |
| Outcome | `lifecycle.Conclusion` | `success`, `failure`, `timed_out`, `cancelled`, `skipped`, `neutral`, `action_required`, `startup_failure` |

A run, job or step always has a Status. A Conclusion is set only once Status
reaches `completed`. The lifecycle package provides:

- `Status.Complete()`, `Running()`, `Pending()` — phase queries
- `Conclusion.Failed()`, `Succeeded()`, `Done()` — outcome queries
- `ConclusionLabel(conclusion, status)` — the single entry point for badge text (`PASS`, `FAIL`, `SKIP`, `CANCEL`, `RUN`, `QUEUE`, …)
- `Color(conclusion, status)` — centralised ANSI palette

Every other package derives labels, colors, exit codes and selection policies
from these primitives instead of comparing raw strings.

### Retrieval state (`internal/retrieval`)

Retrieval outcomes are independent of CI outcomes: a failed CI run with
complete logs is a complete retrieval. Per-job states:

| State | Meaning |
|---|---|
| `Complete` | the full available log was retrieved |
| `Partial` | retrieval succeeded but content may be incomplete |
| `Missing` | the server has no log for the job |
| `Failed` | retrieval was attempted and failed |

The aggregate status is derived by `retrieval.OverallState` — a single source
of truth shared by `Result.summarize` and the report builder.

### CLI types (`internal/cli`)

Commands, formats and findings scope are named types rather than raw strings:

| Type | Values |
|---|---|
| `Command` | `show`, `jobs`, `job`, `logs`, `export`, `cache` |
| `Format` | `text`, `json`, `llm` |
| `FindingsScope` | `failed`, `all` |

### Authentication (`internal/github`)

`AuthSource` records where the token came from: `flag`, `GH_TOKEN`,
`GITHUB_TOKEN`, `gh auth token`, or `none`. The resolution order is encoded in
the constants rather than in a comment.

---

## Testing

```bash
go test ./...
go vet ./...
```

Coverage includes remote parsing, run selection (including ambiguity and no-substitution),
job selection, JSON schema shape, log filtering, error extraction, archive traversal,
symlink rejection and cap enforcement against forged archive sizes, cache invalidation,
ZIP log downloads behind redirects, rate limits, missing logs, partial retrieval,
cancellation and CLI exit codes. Integration tests use `httptest` servers and never touch
real GitHub.

Property-style tests guard the parts where an optimization could silently change
behaviour: the findings prefilter is checked against every pattern's witness and against
generated content (the gated scan must equal an ungated reference scan), the streaming
filter is compared to the in-memory filter across context and cap extremes, and
pagination tests assert page order under concurrent page fetches. `go test -race ./...`
is expected to pass.

---

## Non-goals

Workflow creation/modification/reruns/cancellation, CI configuration editing, automatic
code fixing, remote AI diagnosis, a full GitHub CLI replacement, and multi-provider
support in this release. GitLab CI, Azure Pipelines, Jenkins, live log following, a TUI,
and MCP integration are future work and deliberately not started.
