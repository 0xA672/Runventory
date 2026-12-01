// Package inspection filters log content and extracts likely error lines.
package inspection

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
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
	// TruncatedLines counts lines that exceeded the streaming line limit and
	// were matched on a prefix only. Zero for in-memory filtering, which has no
	// such limit.
	TruncatedLines int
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
//
// It is the in-memory form of StreamErrors and exists for callers that already
// hold the content; report building streams instead.
func ExtractErrors(content []byte, max int) []Finding {
	out, err := StreamErrors(bytes.NewReader(content), max, DefaultMaxLineBytes)
	if err != nil {
		return nil
	}
	return out
}

// DefaultMaxLineBytes bounds how much of a single line is held in memory while
// streaming. CI logs routinely contain very long lines (minified bundles,
// `set -x` dumps); such a line is treated as one truncated line instead of
// aborting the scan or buffering it whole.
const DefaultMaxLineBytes = 1 << 20

// lineScanner yields lines without buffering a whole file, truncating any line
// longer than max.
type lineScanner struct {
	br  *bufio.Reader
	max int
	buf []byte
}

func newLineScanner(r io.Reader, maxLine int) *lineScanner {
	if maxLine <= 0 {
		maxLine = DefaultMaxLineBytes
	}
	return &lineScanner{br: bufio.NewReaderSize(r, 64*1024), max: maxLine}
}

// next returns the next line without its trailing newline, whether it was
// truncated, and io.EOF when the input is exhausted.
func (s *lineScanner) next() (string, bool, error) {
	s.buf = s.buf[:0]
	truncated := false
	sawBytes := false
	for {
		chunk, err := s.br.ReadSlice('\n')
		if len(chunk) > 0 {
			sawBytes = true
			room := s.max - len(s.buf)
			if room < 0 {
				room = 0
			}
			if len(chunk) > room {
				s.buf = append(s.buf, chunk[:room]...)
				truncated = true
			} else {
				s.buf = append(s.buf, chunk...)
			}
		}
		switch {
		case err == nil:
			return strings.TrimSuffix(string(s.buf), "\n"), truncated, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			if !sawBytes {
				return "", false, io.EOF
			}
			return string(s.buf), truncated, nil
		default:
			return "", false, err
		}
	}
}

// lineRing keeps the last size lines in constant space.
type lineRing struct {
	buf  []Line
	next int
	n    int
}

func (r *lineRing) reset(size int) {
	r.buf = make([]Line, size)
	r.next = 0
	r.n = 0
}

func (r *lineRing) push(l Line) {
	if len(r.buf) == 0 {
		return
	}
	r.buf[r.next] = l
	r.next = (r.next + 1) % len(r.buf)
	if r.n < len(r.buf) {
		r.n++
	}
}

// snapshot returns the buffered lines oldest first.
func (r *lineRing) snapshot() []Line {
	if r.n == 0 {
		return nil
	}
	out := make([]Line, 0, r.n)
	start := (r.next - r.n + len(r.buf)) % len(r.buf)
	for i := 0; i < r.n; i++ {
		out = append(out, r.buf[(start+i)%len(r.buf)])
	}
	return out
}

type openMatch struct {
	idx       int
	remaining int
}

// StreamFilter scans r line by line and returns the result Filter produces for
// the same content, while holding only the context window in memory. This is
// what keeps inspection independent of log size.
//
// Patterns are matched per line, which is also how output is reported
// (`job:line:`), so a pattern relying on embedded newlines will not match.
func StreamFilter(r io.Reader, opt FilterOptions, maxLine int) (FilterResult, error) {
	var res FilterResult
	ctx := opt.Context
	if ctx < 0 {
		ctx = 0
	}
	sc := newLineScanner(r, maxLine)
	var (
		ring lineRing
		open []openMatch
	)
	ring.reset(ctx)

	for {
		text, truncated, err := sc.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return res, err
		}
		res.TotalLines++
		if truncated {
			res.TruncatedLines++
		}
		ln := Line{Number: res.TotalLines, Text: text}

		// Deliver this line to matches still collecting after-context.
		// Compact in place as entries finish so the scan stays O(matches ever
		// open) rather than O(lines x matches).
		if len(open) > 0 {
			k := 0
			for i := range open {
				if open[i].remaining == 0 {
					continue
				}
				m := &res.Matches[open[i].idx]
				m.After = append(m.After, ln)
				open[i].remaining--
				if open[i].remaining > 0 {
					open[k] = open[i]
					k++
				}
			}
			open = open[:k]
		}

		if opt.Pattern == nil || opt.Pattern.MatchString(text) {
			res.MatchCount++
			if opt.MaxMatches > 0 && len(res.Matches) >= opt.MaxMatches {
				res.CapApplied = true
			} else {
				res.Matches = append(res.Matches, Match{
					Line:   ln.Number,
					Text:   ln.Text,
					Before: ring.snapshot(),
				})
				if ctx > 0 {
					open = append(open, openMatch{idx: len(res.Matches) - 1, remaining: ctx})
				}
			}
		}
		ring.push(ln)
	}
	return res, nil
}

// StreamErrors is the streaming form of error extraction: one pass, bounded
// memory, same findings as ExtractErrors.
func StreamErrors(r io.Reader, max, maxLine int) ([]Finding, error) {
	if max <= 0 {
		max = 200
	}
	sc := newLineScanner(r, maxLine)
	var out []Finding
	line := 0
	for {
		text, _, err := sc.next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		line++
		for _, p := range patterns {
			if !p.re.MatchString(text) {
				continue
			}
			trimmed := strings.TrimSpace(text)
			// Collapse consecutive identical findings (common in retry loops).
			if len(out) > 0 && out[len(out)-1].Text == trimmed {
				break
			}
			out = append(out, Finding{Kind: p.kind, Line: line, Text: trimmed})
			break
		}
		if len(out) >= max {
			return out, nil
		}
	}
}

// tailChunk is the unit of backward reading in TailLines.
const tailChunk = 64 << 10

// TailLines returns the last n lines of r. Reads go backward from the end in
// bounded chunks, so cost is proportional to the tail rather than to the log.
//
// Line numbers are relative to the returned window; callers that need absolute
// positions must count from the start.
func TailLines(r io.ReadSeeker, n, maxLine int) ([]Line, error) {
	if n <= 0 {
		return nil, nil
	}
	if maxLine <= 0 {
		maxLine = DefaultMaxLineBytes
	}
	size, err := r.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, err
	}
	if size <= 0 {
		return nil, nil
	}

	var (
		collected []string // newest first
		remainder string   // start of the chunk range, completed by the next read
		pos       = size
	)
	buf := make([]byte, tailChunk)
	for pos > 0 && len(collected) < n {
		readSize := int64(len(buf))
		if readSize > pos {
			readSize = pos
		}
		pos -= readSize
		chunk := buf[:readSize]
		if _, err := r.Seek(pos, io.SeekStart); err != nil {
			return nil, err
		}
		if _, err := io.ReadFull(r, chunk); err != nil {
			return nil, err
		}

		parts := strings.Split(string(chunk)+remainder, "\n")
		// A trailing empty element means the range ended on a newline, not that
		// there is an empty last line.
		if len(parts) > 0 && parts[len(parts)-1] == "" {
			parts = parts[:len(parts)-1]
		}
		if pos > 0 {
			remainder = parts[0]
			if len(remainder) > maxLine {
				// One line spans more than the line limit: the backward path
				// would have to hold it whole, so scan forward instead.
				if _, err := r.Seek(0, io.SeekStart); err != nil {
					return nil, err
				}
				return tailByScan(r, n, maxLine)
			}
			parts = parts[1:]
		} else {
			remainder = ""
		}
		for i := len(parts) - 1; i >= 0 && len(collected) < n; i-- {
			collected = append(collected, truncateLine(parts[i], maxLine))
		}
	}

	out := make([]Line, len(collected))
	for i := range collected {
		out[len(collected)-1-i] = Line{Number: len(collected) - i, Text: collected[i]}
	}
	return out, nil
}

// tailByScan is the fallback for logs whose lines exceed the line limit.
func tailByScan(r io.Reader, n, maxLine int) ([]Line, error) {
	sc := newLineScanner(r, maxLine)
	var ring lineRing
	ring.reset(n)
	line := 0
	for {
		text, _, err := sc.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		line++
		ring.push(Line{Number: line, Text: text})
	}
	out := ring.snapshot()
	// Number the window 1..n, matching the backward path. Consumers treat these
	// numbers as positions within the returned tail.
	for i := range out {
		out[i].Number = i + 1
	}
	return out, nil
}

func truncateLine(s string, max int) string {
	if len(s) <= max {
		return s
	}
	// Do not split a UTF-8 rune at the cut point.
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
