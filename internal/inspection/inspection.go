// Package inspection filters log content and extracts likely error lines.
package inspection

import (
	"regexp"
	"strings"
)

// Line is one log line with its 1-based position.
type Line struct {
	Number int
	Text   string
}

// SplitLines splits log content into lines without dropping or rewriting
// content. A trailing newline does not create an extra empty line.
func SplitLines(content []byte) []Line {
	if len(content) == 0 {
		return nil
	}
	parts := strings.Split(string(content), "\n")
	if len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	lines := make([]Line, len(parts))
	for i, p := range parts {
		lines[i] = Line{Number: i + 1, Text: p}
	}
	return lines
}

// FilterOptions controls a text search.
type FilterOptions struct {
	Pattern *regexp.Regexp
	// Context is the number of lines kept before and after each match.
	Context int
	// MaxMatches caps how many matches are rendered. Zero means no cap.
	MaxMatches int
}

// Match is one matching line together with surrounding context.
type Match struct {
	Line   int
	Text   string
	Before []Line
	After  []Line
}

// FilterResult is the outcome of a search.
type FilterResult struct {
	TotalLines int
	MatchCount int
	Matches    []Match
	// CapApplied reports that matches were omitted by MaxMatches.
	CapApplied bool
}

// Filter finds lines matching opt.Pattern. Without a pattern every line is
// reported as a match so callers can reuse the same rendering path.
func Filter(lines []Line, opt FilterOptions) FilterResult {
	res := FilterResult{TotalLines: len(lines)}
	ctx := opt.Context
	if ctx < 0 {
		ctx = 0
	}
	for i, ln := range lines {
		if opt.Pattern != nil && !opt.Pattern.MatchString(ln.Text) {
			continue
		}
		res.MatchCount++
		if opt.MaxMatches > 0 && len(res.Matches) >= opt.MaxMatches {
			res.CapApplied = true
			continue
		}
		from := i - ctx
		if from < 0 {
			from = 0
		}
		to := i + ctx
		if to > len(lines)-1 {
			to = len(lines) - 1
		}
		m := Match{Line: ln.Number, Text: ln.Text}
		m.Before = append(m.Before, lines[from:i]...)
		m.After = append(m.After, lines[i+1:to+1]...)
		res.Matches = append(res.Matches, m)
	}
	return res
}

// Finding is a heuristically detected error line.
type Finding struct {
	Kind string `json:"kind"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

type pattern struct {
	kind string
	re   *regexp.Regexp
}

// Error patterns are heuristics. They are deliberately conservative and are
// never presented as a complete diagnosis.
var patterns = []pattern{
	{"github-annotation", regexp.MustCompile(`^##\[error\]`)},
	{"github-command", regexp.MustCompile(`::error( file=[^:]*)?(line=\d+)?(col=\d+)?::`)},
	{"go-test-failure", regexp.MustCompile(`^--- FAIL: \S`)},
	{"go-test-package", regexp.MustCompile(`^FAIL\s+\S+`)},
	{"go-panic", regexp.MustCompile(`^(panic: |fatal error: )`)},
	{"go-build", regexp.MustCompile(`^\S+\.go:\d+(:\d+)?: `)},
	{"rust-diagnostic", regexp.MustCompile(`^error(\[E\d+\])?: `)},
	{"compiler-error", regexp.MustCompile(`(?i)^\s*(fatal )?error: `)},
	{"error-line", regexp.MustCompile(`(?i)\berror: `)},
	{"pytest-failure", regexp.MustCompile(`^E\s{2,}\S`)},
	{"assertion", regexp.MustCompile(`(?i)^\s*assert(ion)?(error| failed)`)},
	{"npm-error", regexp.MustCompile(`(?i)^npm ERR!`)},
	{"process-exit", regexp.MustCompile(`(?i)process completed with exit code [1-9]\d*`)},
	{"nonzero-exit", regexp.MustCompile(`(?i)(exited|terminated) with (code|status) [1-9]\d*`)},
	{"make-error", regexp.MustCompile(`^make(\[\d+\])?: \*\*\*`)},
	{"cmake-error", regexp.MustCompile(`^CMake Error`)},
	{"dotnet-error", regexp.MustCompile(`(?i)^\s*\S+\(\d+,\d+\): error `)},
	{"java-exception", regexp.MustCompile(`^\s*Exception in thread |^\s*Caused by: `)},
	{"segfault", regexp.MustCompile(`(?i)(segmentation fault|core dumped)`)},
	{"timeout", regexp.MustCompile(`(?i)^\s*(timed out|timeout)( after|:|$)`)},
}

// ExtractErrors returns heuristic error indicators with their line numbers and
// applies a cap so a pathological log cannot dominate a report.
func ExtractErrors(content []byte, max int) []Finding {
	lines := SplitLines(content)
	if max <= 0 {
		max = 200
	}
	var out []Finding
	for _, ln := range lines {
		for _, p := range patterns {
			if !p.re.MatchString(ln.Text) {
				continue
			}
			text := strings.TrimSpace(ln.Text)
			// Collapse consecutive identical findings (common in retry loops).
			if len(out) > 0 && out[len(out)-1].Text == text {
				break
			}
			out = append(out, Finding{Kind: p.kind, Line: ln.Number, Text: text})
			break
		}
		if len(out) >= max {
			break
		}
	}
	return out
}
