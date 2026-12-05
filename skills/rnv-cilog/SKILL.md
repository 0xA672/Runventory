---
name: rnv-cilog
description: Use RunInventory (rnv) to retrieve, inspect, and preserve GitHub Actions CI logs. Use when debugging a failing CI run, searching log output for errors, exporting a report for an AI agent, or checking whether a run succeeded.
license: MIT
compatibility: Go 1.22+ binary `rnv` on PATH; `git` required; `gh` optional
---

# rnv (RunInventory) for agents

`rnv` retrieves and inspects GitHub Actions CI logs. It is built for programs:
machine-readable formats, stable exit codes, and preserved original logs. Prefer it
over raw `gh run view` when you need log content, grep-able output, or a report
an LLM can ingest.

## First-run setup (once)

```bash
# Verify binary
rnv --version            # prints "rnv 0.1.0"
rnv --help               # full usage
```

### Quick start: get a token and run it

Public repositories need no token at all — `rnv` works as-is. For private repos,
exactly one line wires up auth from the GitHub CLI you already use:

```bash
# One-time: hand rnv the token that `gh` already has authenticated with
export GH_TOKEN=$(gh auth token)
```

`GH_TOKEN` is the **second-highest** priority token source in `rnv` (after an explicit
`--token`), so this single export is enough — `rnv` picks it up automatically on every
later run in that shell. No other config is required.

Then run it:

```bash
# Most relevant run for the current branch + commit
rnv

# Or the latest failed run (the usual debugging start)
rnv --failed
```

> Make it permanent: add the export to your shell rc (`~/.bashrc`, `~/.zshrc`, …) or
> your agent/CI environment. In a GitHub Actions job the `GITHUB_TOKEN` secret is
> usually already present, so the export is unnecessary there.

### Token priority (full reference)

If more than one source is set, `rnv` resolves in this order (first non-empty wins):

1. `--token <t>` — explicit flag, highest
2. `$GH_TOKEN` — environment
3. `$GITHUB_TOKEN` — environment
4. `gh auth token` — the `gh` CLI, last resort (only if installed)

```bash
export GH_TOKEN=$(gh auth token)   # sets #2; overrides #3 and #4 in the same shell
```


## Core workflow

```bash
# 1. Inspect the most relevant run for the current branch + commit
rnv                          # prints summary + findings; exit 0 on success

# 2. Inspect the latest FAILED run (most common debugging entry point)
rnv --failed

# 3. Inspect a specific run / attempt
rnv 123456789
rnv 123456789 --attempt 2

# 4. Explicit repo (when not in a git checkout, e.g. an agent acting on a PR)
rnv --repo owner/repo --branch main --failed
rnv --repo owner/repo --commit <sha> --failed
rnv --repo owner/repo --workflow ci.yml --event push --failed
```

## Job-level drill-down

```bash
rnv jobs                     # list jobs with status
rnv job test-windows         # inspect one job (log tail + failed steps)
rnv logs --job test-windows  # full log for one job
```

## Searching logs (agent-friendly)

```bash
# Grep with context across the selected run's logs
rnv logs --grep 'error|FAIL|panic' --context 5

# Limit output size (lines) to keep context windows small
rnv logs --grep 'error' --limit 100

# Only print matching lines + context, no summary
rnv logs --grep 'timeout' --stdout

# Scan all jobs instead of just failed ones (default is failed-only)
rnv logs --findings all --grep 'WARN'
```

`--grep` patterns that are a plain alternation of literals (`error|fail|panic`)
are fast-pathed with byte search; patterns with groups/classes/quantifiers use
the full regexp engine. Both are line-anchored per log line.

## Exporting for an LLM / structured consumption

```bash
# Human-readable report to stdout (default format for `export`)
rnv export

# JSON for programmatic parsing
rnv export --format json

# LLM-optimized: compact, sectioned, no ANSI, designed to be pasted into a model
rnv export --format llm

# Write to a file (useful to keep the report out of context)
rnv export --failed -o ./failure-report/
rnv export --job test-windows -o ./windows.log

# Structured output on the main (no-command) invocation too
rnv --format json
rnv --failed --format llm
```

`--format` values: `text` (default, terminal), `json` (machine), `llm` (compact
sections: Identity, Conclusion, Failed jobs, Logs, Retrieval completeness).

## CI gate / quick check

```bash
# Exit 1 if the selected run's conclusion is not successful (use in CI / agents
# that only need pass/fail, not the logs)
rnv --check
rnv --failed --check        # exit 1 if latest failed run actually failed (always true)
```

Combined with `--check`, an agent can branch: `0` = pass, `1` = fail,
`3` = auth, `4` = run unavailable, `5` = network/API, `6` = incomplete retrieval.

## Caching

`rnv` caches downloaded logs + metadata under `~/.cache/rnv` (override with
`RNV_CACHE_DIR`). This makes repeated agent runs cheap.

```bash
rnv cache info               # what is cached, sizes
rnv cache clear              # wipe cache
rnv cache prune --max-size 1G --max-age 72h   # shrink cache
```

Force re-download when a log may have changed or the cache is stale:

```bash
rnv --refresh            # bypass cache for this run only
rnv --force              # overwrite an existing export file
```

## Exit codes (act on these, not on stdout)

| Code | Meaning                                        | Agent action                      |
|------|------------------------------------------------|-----------------------------------|
| 0    | success (note: a *retrieved* failed CI run is 0)| read findings / export            |
| 1    | general operational failure                    | retry or inspect `--verbose`      |
| 2    | invalid args / config                          | fix the command                   |
| 3    | auth failure                                   | set a token, re-run               |
| 4    | run or logs unavailable                        | check `--repo`/`--branch`/run-id |
| 5    | network / API / rate limit                     | back off and retry               |
| 6    | incomplete retrieval                           | re-run with `--refresh`           |
| 130  | interrupted (SIGINT)                           | treat as user cancel             |

Key nuance: a **failed** CI run that was successfully retrieved exits `0`.
Use `--check` to convert "CI failed" into exit `1` for gating.

## Recommended agent recipe

1. **Fail-fast gate** — run `rnv --failed --check` first.
   - exit 0 → CI passed, stop.
   - exit 1 → CI failed, continue.
   - exit 3/4/5 → surface the auth/availability/network issue, do NOT read logs.
2. **Fetch the report** — `rnv --failed --format llm` for compact context,
   or `rnv --failed --format json` for structured parsing.
3. **Targeted search** — only if the report is too large, narrow with
   `rnv logs --failed --grep '<pattern>' --context 5 --limit 200`.
4. **Drill into one job** — `rnv job <name>` when a specific job failed.
5. **Preserve evidence** — `rnv export --failed -o ./failure-report/` so the
   raw logs survive for later human or agent re-analysis.

## What rnv will NOT do

- It is read-only against the GitHub API; it never modifies runs, PRs, or repos.
- It does not run tests or build artifacts; it retrieves and inspects existing
  CI log output.
- Tokens are never printed or written into reports/logs; they are dropped on
  cross-host redirects.

## Troubleshooting

- **"authentication failure" (exit 3)** — for private repos, ensure one of the
  token sources is set. For public repos it should not fail; check network.
- **"run unavailable" (exit 4)** — the `--repo`/`--branch`/run-id combination
  matched nothing. Verify with `--verbose` and a valid run id from `gh run list`.
- **Stale logs** — the cache is content-addressed; use `--refresh` or
  `rnv cache clear` if a log genuinely changed.
- **Huge logs flooding context** — prefer `--format llm` or `--limit`; use
  `--stdout` to suppress the summary and print only matches.
