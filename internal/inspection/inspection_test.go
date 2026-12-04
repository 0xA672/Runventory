package inspection

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

// filter and extractErrors wrap the ctx-taking entry points for the tests that
// only care about the result; cancellation has its own tests below.
func filter(t testing.TB, lines []Line, opt FilterOptions) FilterResult {
	t.Helper()
	res, err := Filter(context.Background(), lines, opt)
	if err != nil {
		t.Fatalf("Filter: %v", err)
	}
	return res
}

func extractErrors(t testing.TB, content []byte, max int) []Finding {
	t.Helper()
	out, err := ExtractErrors(context.Background(), content, max)
	if err != nil {
		t.Fatalf("ExtractErrors: %v", err)
	}
	return out
}

func TestSplitLines(t *testing.T) {
	if got := SplitLines(nil); got != nil {
		t.Fatalf("empty content: got %v", got)
	}
	got := SplitLines([]byte("a\nb\n"))
	if len(got) != 2 || got[0].Text != "a" || got[1].Number != 2 {
		t.Fatalf("trailing newline: %#v", got)
	}
	got = SplitLines([]byte("a\nb"))
	if len(got) != 2 || got[1].Text != "b" {
		t.Fatalf("no trailing newline: %#v", got)
	}
	got = SplitLines([]byte("a\n\nb"))
	if len(got) != 3 || got[1].Text != "" {
		t.Fatalf("blank line preserved: %#v", got)
	}
}

func TestFilterWithoutPatternReturnsAll(t *testing.T) {
	lines := SplitLines([]byte("one\ntwo\nthree\n"))
	fr := filter(t, lines, FilterOptions{})
	if fr.MatchCount != 3 || len(fr.Matches) != 3 {
		t.Fatalf("got %d matches", fr.MatchCount)
	}
	if fr.Matches[1].Line != 2 {
		t.Fatalf("line numbers wrong: %#v", fr.Matches[1])
	}
}

func TestFilterWithContext(t *testing.T) {
	content := []byte("l1\nl2\nboom error\nl4\nl5\nl6\n")
	lines := SplitLines(content)
	fr := filter(t, lines, FilterOptions{Pattern: regexp.MustCompile("error"), Context: 1})
	if fr.MatchCount != 1 {
		t.Fatalf("matches = %d", fr.MatchCount)
	}
	m := fr.Matches[0]
	if m.Line != 3 || m.Text != "boom error" {
		t.Fatalf("match = %#v", m)
	}
	if len(m.Before) != 1 || m.Before[0].Number != 2 {
		t.Fatalf("before = %#v", m.Before)
	}
	if len(m.After) != 1 || m.After[0].Number != 4 {
		t.Fatalf("after = %#v", m.After)
	}
}

func TestFilterCap(t *testing.T) {
	content := []byte("error 1\nerror 2\nerror 3\n")
	lines := SplitLines(content)
	fr := filter(t, lines, FilterOptions{Pattern: regexp.MustCompile("error"), MaxMatches: 2})
	if !fr.CapApplied || len(fr.Matches) != 2 || fr.MatchCount != 3 {
		t.Fatalf("cap: %#v", fr)
	}
}

// The prefilter must never change which lines match. It relies on regexp's
// documented LiteralPrefix contract ("must begin any match"), and a wrong guess
// silently drops matches, which is the worst possible bug in a log search. The
// case-insensitive patterns here exist to prove the prefix is only used when it
// really is a literal every match contains.
func TestPrefilterIsSound(t *testing.T) {
	corpus := []string{
		"error: boom",
		"ERROR: BOOM",
		"Error: mixed",
		"timeout after 30s",
		"panic: runtime error",
		"step 1 ok",
		"failed to connect",
		"a",
		"",
		"prefix ERROR suffix",
		"errors everywhere",
		"some error: bad thing",
	}
	lines := make([]Line, len(corpus))
	var stream strings.Builder
	for i, text := range corpus {
		lines[i] = Line{Number: i + 1, Text: text}
		stream.WriteString(text)
		stream.WriteByte('\n')
	}
	patterns := []string{
		"error",
		"(?i)error",
		"error|timeout",
		"ERROR",
		"error: \\w+",
		"panic: .*",
		"(?i)boom",
		"^error",
		"fail(ed|ure)?",
		"[Ee]rror",
		"err.*",
		"some error: bad",
	}
	for _, src := range patterns {
		re := regexp.MustCompile(src)
		want := 0
		for _, ln := range lines {
			if re.MatchString(ln.Text) {
				want++
			}
		}
		if got := filter(t, lines, FilterOptions{Pattern: re}); got.MatchCount != want {
			t.Fatalf("pattern %q: in-memory count = %d, plain = %d", src, got.MatchCount, want)
		}
		fr, err := StreamFilter(context.Background(), strings.NewReader(stream.String()), FilterOptions{Pattern: re}, DefaultMaxLineBytes)
		if err != nil {
			t.Fatal(err)
		}
		if fr.MatchCount != want {
			t.Fatalf("pattern %q: streaming count = %d, plain = %d", src, fr.MatchCount, want)
		}
	}
}

// The optimisation must actually engage for patterns that have a literal prefix,
// and stay out of the way when they do not.
func TestPrefilterEngagesOnlyWithLiteralPrefix(t *testing.T) {
	if got := literalPrefix(regexp.MustCompile(`some error: \w+`)); len(got) == 0 {
		t.Fatal("a prefixed pattern produced no prefilter, so the fast path is dead code")
	}
	if got := literalPrefix(regexp.MustCompile("error|timeout")); got != nil {
		t.Fatalf("an alternation of literals produced prefilter %q, which is unsound", got)
	}
	if got := literalPrefix(regexp.MustCompile(`\d+ errors`)); got != nil {
		t.Fatalf("a class-led pattern produced prefilter %q, which is unsound", got)
	}
	// An anchored pattern still starts every match with its literal, so the
	// prefix is sound there too — merely less selective, since the anchor is
	// left to the engine.
	if got := literalPrefix(regexp.MustCompile("^step")); len(got) == 0 {
		t.Fatal("an anchored literal produced no prefilter")
	}
}

// P3: a pattern that is exactly a plain literal must bypass the engine entirely
// (literalOnly), and a pattern that is not must keep it. The bypass is sound
// only because regexp's LiteralPrefix complete bool guarantees every match is
// precisely the literal; the firstLiteral fallback carries no such guarantee and
// must never set literalOnly. Parity with the engine is checked on a corpus
// laden with metacharacters, so a literal like `a\.b` is matched as text.
func TestCompleteLiteralBypass(t *testing.T) {
	corpus := []string{
		"", "error", "error: boom", "ERROR", "Error: mixed", "timeout",
		"timeout after 30s", "npm ERR! code ELIFECYCLE", "npm err! lower",
		"a.b", "aXb", "a\\.b", "ab", "fail", "failed to connect", "FAIL",
		"prefix error suffix", "err", "errors everywhere", "  error: indented",
		"(?:error)", "error|fail", "xerrorx", "step error", "panic: runtime",
	}
	complete := []string{"error", "timeout", "npm ERR!", `a\.b`, "(?:error)", "fail", "ERROR"}
	notComplete := []string{"^error", "(?i)error", "error|fail", "err.*", `\d+`, "fail(ed|ure)?", "[Ee]rror", "error: \\w+"}
	for _, src := range complete {
		opt := FilterOptions{Pattern: regexp.MustCompile(src)}.Prepared()
		if !opt.literalOnly {
			t.Fatalf("complete literal %q did not engage the bypass", src)
		}
	}
	for _, src := range notComplete {
		opt := FilterOptions{Pattern: regexp.MustCompile(src)}.Prepared()
		if opt.literalOnly {
			t.Fatalf("non-literal %q engaged the bypass, which is unsound", src)
		}
	}
	// Parity: bypass and engine agree on every line, both match paths.
	for _, src := range append(append([]string(nil), complete...), notComplete...) {
		re := regexp.MustCompile(src)
		opt := FilterOptions{Pattern: re}.Prepared()
		for _, line := range corpus {
			want := re.MatchString(line)
			if got := opt.matchText(line); got != want {
				t.Fatalf("matchText(%q, %q) = %v, engine = %v", src, line, got, want)
			}
			if got := opt.matchBytes([]byte(line)); got != want {
				t.Fatalf("matchBytes(%q, %q) = %v, engine = %v", src, line, got, want)
			}
		}
	}
	// The caller-supplied Literal override is orthogonal and still validated:
	// a Literal that is not the quoted form of Pattern is dropped, not trusted.
	opt := FilterOptions{Pattern: regexp.MustCompile(`a\.b`), Literal: []byte("a.b")}.Prepared()
	if opt.literalOnly {
		t.Fatal("a caller-supplied Literal must not set the derived literalOnly flag")
	}
	if !opt.matchText("a.b") || opt.matchText("aXb") {
		t.Fatal("Literal override matched incorrectly")
	}
}

// A top-level alternation of literals is matched by byte search instead of the
// engine, which is the common `--grep "error|fail|panic"` case. The extraction is
// structural: every form whose meaning is not exactly "contains one of these"
// must be declined.
func TestAlternationLiteralsExtraction(t *testing.T) {
	engaged := []string{
		"error|timeout",
		"fail|panic|boom",
		"foo|bar",
		"错误|失败",
	}
	for _, src := range engaged {
		if lits := alternationLiterals(regexp.MustCompile(src)); len(lits) < 2 {
			t.Fatalf("%q: extracted %#v, want at least two literals", src, lits)
		}
	}
	declined := []string{
		"(?i)error|timeout", // case folding is not a byte match
		"error|",            // an empty branch matches every line
		"(error|timeout)",   // grouped but semantically equal: still decline
		"error|.*",
		"^error|timeout",
		"err(or)?|timeout",
		"error|timeout+",
		"[Ee]rror|timeout",
	}
	for _, src := range declined {
		if lits := alternationLiterals(regexp.MustCompile(src)); lits != nil {
			t.Fatalf("%q: extracted %#v, want the engine to keep it", src, lits)
		}
	}
}

// The literal-alternation path must agree with the engine on every line.
func TestAlternationLiteralsMatchEngine(t *testing.T) {
	corpus := []string{
		"an error happened",
		"ERROR: loud",
		"a timeout occurred",
		"panic: nil map",
		"nothing to see",
		"",
		"errors and timeouts both",
	}
	var stream strings.Builder
	lines := make([]Line, len(corpus))
	for i, text := range corpus {
		lines[i] = Line{Number: i + 1, Text: text}
		stream.WriteString(text)
		stream.WriteByte('\n')
	}
	for _, src := range []string{"error|timeout", "panic|error", "错误|失败", "absent|missing"} {
		re := regexp.MustCompile(src)
		want := 0
		for _, ln := range lines {
			if re.MatchString(ln.Text) {
				want++
			}
		}
		if got := filter(t, lines, FilterOptions{Pattern: re}); got.MatchCount != want {
			t.Fatalf("pattern %q: in-memory count = %d, engine = %d", src, got.MatchCount, want)
		}
		fr, err := StreamFilter(context.Background(), strings.NewReader(stream.String()), FilterOptions{Pattern: re}, DefaultMaxLineBytes)
		if err != nil {
			t.Fatal(err)
		}
		if fr.MatchCount != want {
			t.Fatalf("pattern %q: streaming count = %d, engine = %d", src, fr.MatchCount, want)
		}
	}
}

func TestExtractErrors(t *testing.T) {
	content := []byte(`setting up
##[error]Process completed with exit code 1
ok line
--- FAIL: TestThing (0.01s)
error: cannot find value
PASS
make: *** [Makefile:3: test] Error 2
all good
`)
	got := extractErrors(t, content, 10)
	if len(got) < 4 {
		t.Fatalf("expected several findings, got %#v", got)
	}
	wantKinds := map[string]bool{"github-annotation": false, "go-test-failure": false, "rust-diagnostic": false, "make-error": false}
	sawCompilerText := false
	for _, f := range got {
		if _, ok := wantKinds[f.Kind]; ok {
			wantKinds[f.Kind] = true
		}
		if strings.Contains(f.Text, "cannot find value") {
			sawCompilerText = true
		}
		if f.Line < 1 {
			t.Fatalf("finding without line: %#v", f)
		}
	}
	for kind, seen := range wantKinds {
		if !seen {
			t.Fatalf("expected a %s finding, got %#v", kind, got)
		}
	}
	if !sawCompilerText {
		t.Fatalf("compiler error line not extracted: %#v", got)
	}
}

func TestExtractErrorsIgnoresNoise(t *testing.T) {
	content := []byte("Building...\nAll tests passed\ncoverage: 91%\nerror-free build complete\n")
	if got := extractErrors(t, content, 10); len(got) != 0 {
		t.Fatalf("unexpected findings: %#v", got)
	}
}

func TestExtractErrorsDedupeAndCap(t *testing.T) {
	content := []byte("error: same\nerror: same\nerror: same\nerror: other\n")
	got := extractErrors(t, content, 2)
	if len(got) != 2 {
		t.Fatalf("cap not applied: %#v", got)
	}
	got = extractErrors(t, content, 10)
	if len(got) != 2 {
		t.Fatalf("dedupe not applied: %#v", got)
	}
}

// Streaming is the implementation the CLI uses, so it must agree with the
// in-memory filter exactly: same lines, same numbering, same context, same cap.
func TestStreamFilterMatchesFilter(t *testing.T) {
	contents := []string{
		"",
		"a\nb\n",
		"a\nb",
		"error 1\nerror 2\nerror 3\n",
		"l1\nl2\nboom error\nl4\nl5\nl6\n",
		"\n\n\nerror\n",
		"a\n\nb\nerror\nc\n",
	}
	patterns := []string{"", "error", "a", "nomatch"}
	for _, content := range contents {
		for _, pat := range patterns {
			for _, ctx := range []int{0, 1, 2, 5} {
				for _, max := range []int{0, 1, 2} {
					opt := FilterOptions{Context: ctx, MaxMatches: max}
					if pat != "" {
						opt.Pattern = regexp.MustCompile(pat)
					}
					want := filter(t, SplitLines([]byte(content)), opt)
					got, err := StreamFilter(context.Background(), strings.NewReader(content), opt, DefaultMaxLineBytes)
					if err != nil {
						t.Fatalf("pattern %q ctx %d max %d: %v", pat, ctx, max, err)
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("pattern %q ctx %d max %d on %q:\nstream = %#v\nmemory = %#v",
							pat, ctx, max, content, got, want)
					}
				}
			}
		}
	}
}

// A chunk boundary is only legal at the start of a line, and each chunk must
// know the global number of its first line, or the merged output would renumber
// matches.
func TestSplitChunksAlignsToLineStarts(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 200; i++ {
		fmt.Fprintf(&b, "line %d with some width\n", i)
	}
	data := []byte(b.String())
	for _, parts := range []int{1, 2, 3, 7, 32, 500} {
		chunks, err := SplitChunks(context.Background(), bytes.NewReader(data), int64(len(data)), parts)
		if err != nil {
			t.Fatalf("%d parts: %v", parts, err)
		}
		if len(chunks) == 0 || len(chunks) > parts {
			t.Fatalf("%d parts: got %d chunks", parts, len(chunks))
		}
		if chunks[0].Offset != 0 || chunks[0].FirstLine != 1 {
			t.Fatalf("%d parts: first chunk = %#v", parts, chunks[0])
		}
		for i, c := range chunks {
			if c.Offset > 0 && data[c.Offset-1] != '\n' {
				t.Fatalf("%d parts: chunk %d starts mid-line at %d", parts, i, c.Offset)
			}
			wantLine := bytes.Count(data[:c.Offset], []byte{'\n'}) + 1
			if c.FirstLine != wantLine {
				t.Fatalf("%d parts: chunk %d first line = %d, want %d", parts, i, c.FirstLine, wantLine)
			}
			if i+1 < len(chunks) {
				if c.Offset+c.Length != chunks[i+1].Offset {
					t.Fatalf("%d parts: gap or overlap at chunk %d", parts, i)
				}
			} else if c.Offset+c.Length != int64(len(data)) {
				t.Fatalf("%d parts: last chunk ends at %d, want %d", parts, c.Offset+c.Length, len(data))
			}
		}
	}
}

// An over-long line must be matched on a bounded prefix and reported, not
// buffered whole and not skipped.
func TestStreamFilterTruncatesLongLines(t *testing.T) {
	long := strings.Repeat("x", 4096)
	content := "short\nerror " + long + "\ntail\n"
	got, err := StreamFilter(context.Background(), strings.NewReader(content),
		FilterOptions{Pattern: regexp.MustCompile("^error")}, 256)
	if err != nil {
		t.Fatal(err)
	}
	if got.TotalLines != 3 {
		t.Fatalf("total lines = %d, want 3", got.TotalLines)
	}
	if got.TruncatedLines != 1 {
		t.Fatalf("truncated lines = %d, want 1", got.TruncatedLines)
	}
	if got.MatchCount != 1 || len(got.Matches) != 1 {
		t.Fatalf("matches = %#v", got.Matches)
	}
	if len(got.Matches[0].Text) != 256 {
		t.Fatalf("matched text length = %d, want 256", len(got.Matches[0].Text))
	}
}

// Output is reported per line, so matching is per line too.
func TestStreamFilterMatchesPerLine(t *testing.T) {
	got, err := StreamFilter(context.Background(), strings.NewReader("a\nb\n"),
		FilterOptions{Pattern: regexp.MustCompile("a\nb")}, DefaultMaxLineBytes)
	if err != nil {
		t.Fatal(err)
	}
	if got.MatchCount != 0 {
		t.Fatalf("a cross-line pattern must not match: %#v", got.Matches)
	}
}

func TestStreamErrorsMatchesExtractErrors(t *testing.T) {
	content := []byte("setting up\n##[error]Process completed with exit code 1\nok\n" +
		"--- FAIL: TestThing\nerror: cannot find value\nPASS\n" +
		"make: *** [Makefile:3: test] Error 2\nerror: cannot find value\n")
	for _, max := range []int{0, 1, 2, 50} {
		want := extractErrors(t, content, max)
		got, err := StreamErrors(context.Background(), bytes.NewReader(content), max, DefaultMaxLineBytes)
		if err != nil {
			t.Fatalf("max %d: %v", max, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("max %d:\nstream = %#v\nmemory = %#v", max, got, want)
		}
	}
}

// Findings are stored with strings.TrimSpace, so the duplicate collapse must
// trim the same Unicode whitespace. A line terminator the byte form does not
// recognise would leave two identical findings side by side.
func TestStreamErrorsCollapsesDuplicatesAcrossUnicodeWhitespace(t *testing.T) {
	for _, space := range []string{"\u00a0", "\u2028", "\u3000"} {
		content := []byte("error: boom" + space + "\nerror: boom" + space + "\n")
		got, err := StreamErrors(context.Background(), bytes.NewReader(content), 0, DefaultMaxLineBytes)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 {
			t.Fatalf("%q-terminated duplicates: %d findings, want 1 (%#v)", space, len(got), got)
		}
		if want := "error: boom"; got[0].Text != want {
			t.Fatalf("finding text = %q, want %q", got[0].Text, want)
		}
	}
}

// An empty but non-nil Literal used to satisfy the "is a literal set" check and
// make bytes.Contains match every line. FilterOptions is exported, so it must
// fall through to Pattern instead of silently dumping the whole log.
func TestEmptyLiteralFallsBackToPattern(t *testing.T) {
	re := regexp.MustCompile("boom")
	for name, opt := range map[string]FilterOptions{
		"raw":       {Pattern: re, Literal: []byte("")},
		"prefilter": FilterOptions{Pattern: re, Literal: []byte("")}.withPrefilter(),
	} {
		if opt.matchBytes([]byte("quiet")) {
			t.Fatalf("%s: empty Literal matched an unrelated line", name)
		}
		if !opt.matchBytes([]byte("boom")) {
			t.Fatalf("%s: empty Literal suppressed the real pattern", name)
		}
	}
}

// withPrefilter must be idempotent: the CLI derives it once per command and
// reuses the value for every log, so a second call must not rebuild (or lose)
// the compiled matchers.
func TestWithPrefilterIsIdempotent(t *testing.T) {
	once := FilterOptions{Pattern: regexp.MustCompile("err|fail")}.withPrefilter()
	twice := once.withPrefilter()
	if once.literalSet == nil {
		t.Fatal("no automaton built for a plain literal alternation")
	}
	if twice.literalSet != once.literalSet || len(twice.literals) != len(once.literals) {
		t.Fatal("withPrefilter rebuilt or dropped the derived matchers")
	}
}

func TestTailLines(t *testing.T) {
	cases := []struct {
		name    string
		content string
		n       int
		want    []string
	}{
		{"fewer than requested", "a\nb\n", 5, []string{"a", "b"}},
		{"exact", "a\nb\nc\n", 3, []string{"a", "b", "c"}},
		{"last two", "a\nb\nc\n", 2, []string{"b", "c"}},
		{"no trailing newline", "a\nb\nc", 2, []string{"b", "c"}},
		{"empty", "", 3, []string{}},
		{"single line without newline", "only", 3, []string{"only"}},
		{"trailing blank line", "a\n\n", 2, []string{"a", ""}},
		{"crlf preserved", "a\r\nb\r\n", 2, []string{"a\r", "b\r"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lines, err := TailLines(strings.NewReader(tc.content), tc.n, DefaultMaxLineBytes)
			if err != nil {
				t.Fatal(err)
			}
			got := make([]string, len(lines))
			for i, ln := range lines {
				got[i] = ln.Text
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("tail = %#v, want %#v", got, tc.want)
			}
		})
	}
}

// The tail must be found across chunk boundaries, not only within one read.
func TestTailLinesAcrossChunks(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 20000; i++ {
		fmt.Fprintf(&b, "line %05d\n", i)
	}
	lines, err := TailLines(strings.NewReader(b.String()), 3, DefaultMaxLineBytes)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"line 19997", "line 19998", "line 19999"}
	got := make([]string, len(lines))
	for i, ln := range lines {
		got[i] = ln.Text
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tail = %#v, want %#v", got, want)
	}
}

// A log whose single line exceeds the line limit falls back to a streaming
// scan, still bounded, instead of buffering the whole line.
func TestTailLinesHandlesHugeLines(t *testing.T) {
	long := strings.Repeat("y", 200*1024)
	content := "first\n" + long + "\nlast\n"
	lines, err := TailLines(strings.NewReader(content), 2, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 {
		t.Fatalf("tail length = %d, want 2", len(lines))
	}
	if len(lines[0].Text) != 1024 {
		t.Fatalf("huge line not truncated: %d bytes", len(lines[0].Text))
	}
	if lines[1].Text != "last" {
		t.Fatalf("last line = %q", lines[1].Text)
	}
}

// Both tail paths must number the returned window the same way: 1..n.
func TestTailLinesNumberingParity(t *testing.T) {
	plain := "a\nb\nc\nd\ne\n"
	// A line over the limit forces the forward-scan fallback.
	withHuge := "a\nb\nc\n" + strings.Repeat("y", 2048) + "\nd\ne\n"
	for name, content := range map[string]string{"backward": plain, "scan": withHuge} {
		t.Run(name, func(t *testing.T) {
			lines, err := TailLines(strings.NewReader(content), 2, 1024)
			if err != nil {
				t.Fatal(err)
			}
			want := []Line{{Number: 1, Text: "d"}, {Number: 2, Text: "e"}}
			if !reflect.DeepEqual(lines, want) {
				t.Fatalf("lines = %#v, want %#v", lines, want)
			}
		})
	}
}

// Regression guard: finished after-context entries must be dropped, otherwise
// every line rescans every match ever opened and the scan goes quadratic.
func TestStreamFilterManyMatchesStaysLinear(t *testing.T) {
	const lines = 200000
	var b strings.Builder
	for i := 0; i < lines; i++ {
		b.WriteString("error: line\n")
	}
	start := time.Now()
	res, err := StreamFilter(context.Background(), strings.NewReader(b.String()), FilterOptions{
		Pattern: regexp.MustCompile(`error: `),
		Context: 1,
	}, DefaultMaxLineBytes)
	if err != nil {
		t.Fatal(err)
	}
	if res.MatchCount != lines || len(res.Matches) != lines {
		t.Fatalf("matches = %d/%d, want %d", len(res.Matches), res.MatchCount, lines)
	}
	if got := len(res.Matches[0].After); got != 1 {
		t.Fatalf("first match after-context = %d lines, want 1", got)
	}
	if got := len(res.Matches[lines-1].After); got != 0 {
		t.Fatalf("last match after-context = %d lines, want 0", got)
	}
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Fatalf("scan took %s; after-context is not being compacted", elapsed)
	}
}

// Extreme context windows must behave exactly like the in-memory filter,
// including when the window is larger than the log.
func TestStreamFilterExtremeContext(t *testing.T) {
	contents := []string{"a\n", "a", "a\nb\nc\n", "x\nerror\ny\n", "", "\n"}
	patterns := []*regexp.Regexp{nil, regexp.MustCompile("a"), regexp.MustCompile("error")}
	for _, content := range contents {
		for _, pat := range patterns {
			for _, ctx := range []int{0, 1, 2, 100, 1000} {
				for _, max := range []int{0, 1, 3} {
					opt := FilterOptions{Pattern: pat, Context: ctx, MaxMatches: max}
					want := filter(t, SplitLines([]byte(content)), opt)
					got, err := StreamFilter(context.Background(), strings.NewReader(content), opt, DefaultMaxLineBytes)
					if err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("content %q pat %v ctx %d max %d:\n stream=%#v\n memory=%#v",
							content, pat, ctx, max, got, want)
					}
				}
			}
		}
	}
}

// A line exactly at the scan limit must not be truncated; one byte more must be.
func TestLineScannerLimitIsInclusive(t *testing.T) {
	for _, n := range []int{2, 5, 64 * 1024, 64*1024 + 1, 200 * 1024} {
		line := strings.Repeat("x", n)
		sc := newLineScanner(strings.NewReader(line+"\n"), n)
		got, truncated, err := sc.nextBytes()
		if err != nil {
			t.Fatal(err)
		}
		if truncated || len(got) != n {
			t.Fatalf("line of %d bytes at limit %d: len=%d truncated=%v", n, n, len(got), truncated)
		}
		sc = newLineScanner(strings.NewReader(line+"\n"), n-1)
		got, truncated, err = sc.nextBytes()
		if err != nil {
			t.Fatal(err)
		}
		if !truncated || len(got) != n-1 {
			t.Fatalf("line of %d bytes at limit %d: len=%d truncated=%v", n, n-1, len(got), truncated)
		}
		// The next call must report EOF, not repeat content.
		if _, _, err := sc.nextBytes(); err == nil {
			t.Fatal("expected EOF after the only line")
		}
	}
}

// Very long lines spanning many reader buffer fills must be consumed, reported
// once, and not break line numbering.
func TestLiteralMatchesLikePattern(t *testing.T) {
	content := []byte("step 1\nsome error: boom\nstep 3\nerror again\n")
	lines := SplitLines(content)
	const pat = "error"

	withRe := filter(t, lines, FilterOptions{Pattern: regexp.MustCompile(pat)})
	withLit := filter(t, lines, FilterOptions{Pattern: regexp.MustCompile(pat), Literal: []byte(pat)})
	if withLit.MatchCount != withRe.MatchCount {
		t.Fatalf("literal matches = %d, regexp = %d", withLit.MatchCount, withRe.MatchCount)
	}
	for i := range withRe.Matches {
		if withRe.Matches[i].Line != withLit.Matches[i].Line {
			t.Fatalf("match %d line = %d, regexp = %d", i, withLit.Matches[i].Line, withRe.Matches[i].Line)
		}
	}

	reRes, err := StreamFilter(context.Background(), bytes.NewReader(content), FilterOptions{Pattern: regexp.MustCompile(pat)}, DefaultMaxLineBytes)
	if err != nil {
		t.Fatal(err)
	}
	litRes, err := StreamFilter(context.Background(), bytes.NewReader(content), FilterOptions{
		Pattern: regexp.MustCompile(pat), Literal: []byte(pat),
	}, DefaultMaxLineBytes)
	if err != nil {
		t.Fatal(err)
	}
	if litRes.MatchCount != reRes.MatchCount {
		t.Fatalf("stream literal = %d, regexp = %d", litRes.MatchCount, reRes.MatchCount)
	}
	// A literal with no occurrence must match nothing.
	if got := filter(t, lines, FilterOptions{Literal: []byte("absent")}); got.MatchCount != 0 {
		t.Fatalf("matchCount = %d, want 0", got.MatchCount)
	}
}

// A literal search must not be confused by regex metacharacters in the log.
func TestLiteralTreatsMetacharactersAsText(t *testing.T) {
	lines := SplitLines([]byte("a.b\naXb\n"))
	got := filter(t, lines, FilterOptions{Pattern: regexp.MustCompile(`a\.b`), Literal: []byte("a.b")})
	if got.MatchCount != 1 || got.Matches[0].Text != "a.b" {
		t.Fatalf("matches = %#v", got.Matches)
	}
}

func TestLineScannerMultiChunkLongLine(t *testing.T) {
	long := strings.Repeat("y", 500*1024)
	content := "first\n" + long + "\nthird\n"
	got, err := StreamFilter(context.Background(), strings.NewReader(content), FilterOptions{}, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if got.TotalLines != 3 {
		t.Fatalf("total lines = %d, want 3", got.TotalLines)
	}
	if got.TruncatedLines != 1 {
		t.Fatalf("truncated = %d, want 1", got.TruncatedLines)
	}
	if len(got.Matches) != 3 || got.Matches[0].Text != "first" || got.Matches[2].Text != "third" {
		t.Fatalf("matches = %#v", got.Matches)
	}
	if len(got.Matches[1].Text) != 1024 {
		t.Fatalf("long line prefix = %d bytes, want 1024", len(got.Matches[1].Text))
	}
}

// StreamFilterFn must deliver exactly what StreamFilter collects, including
// context blocks and the MaxMatches cap, while holding only the context window.
func TestStreamFilterFnMatchesStreamFilter(t *testing.T) {
	content := "alpha\nerr one\nbeta\nerr two\ngamma\nerr three\n"
	cases := []FilterOptions{
		{Pattern: regexp.MustCompile("err")},
		{Pattern: regexp.MustCompile("err"), Context: 1},
		{Pattern: regexp.MustCompile("err"), Context: 2, MaxMatches: 2},
		{Pattern: regexp.MustCompile("err|alpha|gamma"), Context: 1},
		{Literal: []byte("err"), Context: 1},
	}
	for i, opt := range cases {
		want, err := StreamFilter(context.Background(), strings.NewReader(content), opt, DefaultMaxLineBytes)
		if err != nil {
			t.Fatalf("case %d: StreamFilter: %v", i, err)
		}
		var got []Match
		stats, err := StreamFilterFn(context.Background(), strings.NewReader(content), opt, DefaultMaxLineBytes, func(m Match) error {
			got = append(got, m)
			return nil
		})
		if err != nil {
			t.Fatalf("case %d: StreamFilterFn: %v", i, err)
		}
		if stats.TotalLines != want.TotalLines || stats.MatchCount != want.MatchCount ||
			stats.CapApplied != want.CapApplied || stats.TruncatedLines != want.TruncatedLines {
			t.Fatalf("case %d: stats = %+v, want total=%d matches=%d cap=%v truncated=%d",
				i, stats, want.TotalLines, want.MatchCount, want.CapApplied, want.TruncatedLines)
		}
		if !reflect.DeepEqual(got, want.Matches) {
			t.Fatalf("case %d: emitted matches = %#v, want %#v", i, got, want.Matches)
		}
	}
}

// An emit failure must stop the scan and surface to the caller.
func TestStreamFilterFnStopsOnEmitError(t *testing.T) {
	stop := errors.New("stop")
	emitted := 0
	_, err := StreamFilterFn(context.Background(), strings.NewReader("err\nok\nerr\n"),
		FilterOptions{Pattern: regexp.MustCompile("err")}, DefaultMaxLineBytes,
		func(Match) error {
			emitted++
			return stop
		})
	if !errors.Is(err, stop) {
		t.Fatalf("err = %v, want %v", err, stop)
	}
	if emitted != 1 {
		t.Fatalf("emitted %d matches after the first error, want 1", emitted)
	}
}

// The alternation automaton must match exactly what the regexp matches, case
// sensitivity included.
func TestAlternationAutomatonMatchesRegexp(t *testing.T) {
	const pat = "err|fail|timeout"
	re := regexp.MustCompile(pat)
	opt := FilterOptions{Pattern: re}.withPrefilter()
	if opt.literalSet == nil {
		t.Fatal("no automaton built for a plain literal alternation")
	}
	for _, line := range []string{
		"error: boom", "an err", "FAIL fast", "fail", "timeout after 1s", "ERROR", "fine", "",
	} {
		want := re.MatchString(line)
		if got := opt.matchBytes([]byte(line)); got != want {
			t.Fatalf("%q: matchBytes = %v, want %v", line, got, want)
		}
		if got := opt.matchText(line); got != want {
			t.Fatalf("%q: matchText = %v, want %v", line, got, want)
		}
	}
}

// Suffix relationships are where a multi-needle scan tends to go wrong: matching
// "error" must also report "err", and the failure links are what make that work.
// The regexp parser factors such alternations, so the automaton is exercised
// directly here.
func TestAutomatonHandlesSuffixNeedles(t *testing.T) {
	needles := [][]byte{[]byte("err"), []byte("error"), []byte("erro"), []byte("timeout")}
	a := buildAutomaton(needles, false)
	want := func(line string) bool {
		for _, n := range needles {
			if bytes.Contains([]byte(line), n) {
				return true
			}
		}
		return false
	}
	for _, line := range []string{"err", "error", "erro", "errno", "timed out", "timeout", "ok", "ERR"} {
		if got := a.Match([]byte(line)); got != want(line) {
			t.Fatalf("%q: automaton = %v, want %v", line, got, want(line))
		}
	}
}

// MatchString must agree with Match on every input, including NUL and
// high-byte content, since the decoded path relies on it.
func TestAutomatonMatchStringParity(t *testing.T) {
	needles := [][]byte{[]byte("err"), []byte("fail"), []byte("timeout"), []byte("错误"), []byte("\x00\xff")}
	a := buildAutomaton(needles, false)
	corpus := []string{
		"", "error: boom", "FAIL fast", "a timeout occurred", "an 错误 happened",
		"nothing here", "err", "fail", "timeout", "错误", "\x00", "\xff", "a\x00b",
		"err\x00fail", "time\xffout", "错误err", "x错误y",
	}
	for _, line := range corpus {
		want := a.Match([]byte(line))
		if got := a.MatchString(line); got != want {
			t.Fatalf("%q: MatchString = %v, Match = %v", line, got, want)
		}
	}
}

// Past the table-size cap the automaton is not built and the per-literal loop
// must still produce the right answer.
func TestAlternationFallsBackWhenTooLarge(t *testing.T) {
	long := strings.Repeat("x", maxAutomatonNeedleBytes-len("aaa")+1)
	re := regexp.MustCompile("aaa|" + long)
	opt := FilterOptions{Pattern: re}.withPrefilter()
	if opt.literalSet != nil {
		t.Fatal("automaton built past maxAutomatonNeedleBytes")
	}
	for _, line := range []string{"aaa", long, "aab"} {
		if got, want := opt.matchBytes([]byte(line)), re.MatchString(line); got != want {
			t.Fatalf("%q: got %v, want %v", line, got, want)
		}
	}
}

// literalPrefix may only return a literal that every match of the pattern
// contains: the prefilter rejects a line on that basis, so an unsound literal
// would silently drop matches. Anchored and grouped patterns must still get
// one, since the anchor contributes no text.
func TestLiteralPrefixIsSound(t *testing.T) {
	patterns := []string{
		`^step`, `^.*error`, `^\d+ errors`, `(error): \d+`, `\berror\b`,
		`error|timeout`, `(?i)error`, `err(or)?`, `x{2,5}y`, `x{0,5}y`,
		`a+b`, `a*b`, `^$`, `.*`, `[ab]+c`, `^panic:`, `(?m)^foo`,
		`^--- FAIL: \S`, `^FAIL\s+\S+`, `^\S+\.go:\d+(:\d+)?: `,
		`::error( file=[^:]*)?(line=\d+)?::`, `(?i)^\s*(fatal )?error: `,
		`(?i)(exited|terminated) with (code|status) [1-9]\d*`, `^\s*E\s{2,}\S`,
		`^make(\[\d+\])?: \*\*\*`, `foo|^bar`, `^a|^b`, `^a$`, `\Aab\z`,
	}
	corpus := []string{
		"", " ", "step", "step 1", "  step", "astep", "error: 5", "error:",
		"5 errors", "an error occurred", "timeout", "panic: boom", "foo bar",
		"xxxy", "y", "xy", "ab", "aaab", "b", "ERROR", "err", "or", "errr",
		"a", "c", "abc", "ac", "xxy", "\tstep", "--- FAIL: TestX", "FAIL\tpkg\t0.2s",
		"main.go:12:3: undefined: x", "::error file=a.go,line=3::broken",
		"  fatal error: stdlib.h: no such file", "exited with code 127",
		"terminated with status 137", "E   AssertionError", "make: *** [t] Error 1",
		"make[2]: *** [x] Error 2", "bar", "foo",
	}
	for _, src := range patterns {
		re := regexp.MustCompile(src)
		lit := literalPrefix(re)
		for _, line := range corpus {
			if re.MatchString(line) && lit != nil && !strings.Contains(line, string(lit)) {
				t.Fatalf("literalPrefix(%q) = %q, but it does not occur in match %q", src, lit, line)
			}
		}
	}
	// Anchored literals must still engage: the fast path is otherwise dead for
	// every `^`-anchored pattern, which is most of the error patterns.
	for src, want := range map[string]string{
		`^step`:    "step",
		`^panic:`:  "panic:",
		`(?m)^foo`: "foo",
		`\bfoo\b`:  "foo",
	} {
		if got := string(literalPrefix(regexp.MustCompile(src))); got != want {
			t.Fatalf("literalPrefix(%q) = %q, want %q", src, got, want)
		}
	}
	// Exhaustive over a small alphabet: every string up to length 6.
	small := []string{
		`^ab`, `ab`, `a+b`, `a*b`, `(a|b)c`, `a{2,3}b`, `^a|b`, `\bab\b`, `a$`,
		`^$`, `ab|ba`, `(?i)ab`, `[^a]b`, `^a(b|c)*$`, `(ab)+`, `(ab)*`, `^a|b$`,
	}
	for _, src := range small {
		re := regexp.MustCompile(src)
		lit := literalPrefix(re)
		var rec func(prefix string, depth int)
		rec = func(prefix string, depth int) {
			if re.MatchString(prefix) && lit != nil && !strings.Contains(prefix, string(lit)) {
				t.Fatalf("literalPrefix(%q) = %q, but it does not occur in match %q", src, lit, prefix)
			}
			if depth == 0 {
				return
			}
			for _, c := range "ab" {
				rec(prefix+string(c), depth-1)
			}
		}
		rec("", 6)
	}
}

// An alternation-heavy grep, to keep the automaton/loop trade-off behind
// maxAutomatonNeedleBytes measurable rather than assumed.
func BenchmarkAlternationMatch(b *testing.B) {
	rng := rand.New(rand.NewSource(3))
	lines := make([][]byte, 4096)
	for i := range lines {
		ln := make([]byte, 100)
		for j := range ln {
			ln[j] = byte('a' + rng.Intn(26))
		}
		lines[i] = ln
	}
	lits := make([][]byte, 16)
	for i := range lits {
		lit := make([]byte, 8)
		for j := range lit {
			lit[j] = byte('a' + rng.Intn(26))
		}
		lits[i] = lit
	}
	loop := FilterOptions{literals: lits}
	auto := FilterOptions{literalSet: buildAutomaton(lits, false)}
	for _, tc := range []struct {
		name string
		opt  FilterOptions
	}{{"loop", loop}, {"automaton", auto}} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				tc.opt.matchBytes(lines[i&4095])
			}
		})
	}
}

// cancelAfter cancels ctx once the reader has produced n bytes, which makes a
// mid-scan cancellation deterministic without racing a goroutine.
type cancelAfter struct {
	r      io.Reader
	cancel context.CancelFunc
	after  int
	read   int
}

func (c *cancelAfter) Read(p []byte) (int, error) {
	if c.read >= c.after {
		c.cancel()
	}
	n, err := c.r.Read(p)
	c.read += n
	return n, err
}

// errReader fails any read, so a test can prove nothing was read.
type errReader struct{ err error }

func (e *errReader) Read([]byte) (int, error) { return 0, e.err }

// A cancelled context must stop every scan entry point promptly, and the caller
// must be able to tell a partial result from a complete one: each returns
// ctx.Err() alongside whatever it had accumulated.
func TestScansStopOnCancellation(t *testing.T) {
	const lines = 20000
	var b strings.Builder
	for i := 0; i < lines; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	content := b.String()

	t.Run("already cancelled does no work", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		boom := &errReader{err: errors.New("must not be read")}
		if _, err := StreamFilterFn(ctx, boom, FilterOptions{}, DefaultMaxLineBytes, func(Match) error { return nil }); !errors.Is(err, context.Canceled) {
			t.Fatalf("StreamFilterFn err = %v, want context.Canceled", err)
		}
		if err := EachLine(ctx, boom, DefaultMaxLineBytes, func([]byte, bool) bool { return true }); !errors.Is(err, context.Canceled) {
			t.Fatalf("EachLine err = %v, want context.Canceled", err)
		}
		if _, err := StreamErrors(ctx, boom, 0, DefaultMaxLineBytes); !errors.Is(err, context.Canceled) {
			t.Fatalf("StreamErrors err = %v, want context.Canceled", err)
		}
		if _, err := Filter(ctx, SplitLines([]byte("a\nb\n")), FilterOptions{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("Filter err = %v, want context.Canceled", err)
		}
		if _, err := SplitChunks(ctx, bytes.NewReader([]byte("a\nb\n")), 4, 2); !errors.Is(err, context.Canceled) {
			t.Fatalf("SplitChunks err = %v, want context.Canceled", err)
		}
	})

	t.Run("mid-scan", func(t *testing.T) {
		// Cancel after ~1000 lines; the next 256-line check must notice.
		after := len("line 0\n") * 1000
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := &cancelAfter{r: strings.NewReader(content), cancel: cancel, after: after}

		stats, err := StreamFilterFn(ctx, r, FilterOptions{Pattern: regexp.MustCompile("line")}, DefaultMaxLineBytes, func(Match) error { return nil })
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("StreamFilterFn err = %v, want context.Canceled", err)
		}
		if stats.TotalLines == 0 || stats.TotalLines >= lines {
			t.Fatalf("scan read %d of %d lines; want a partial scan", stats.TotalLines, lines)
		}

		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()
		seen := 0
		err = EachLine(ctx2, &cancelAfter{r: strings.NewReader(content), cancel: cancel2, after: after}, DefaultMaxLineBytes, func([]byte, bool) bool {
			seen++
			return true
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("EachLine err = %v, want context.Canceled", err)
		}
		if seen == 0 || seen >= lines {
			t.Fatalf("EachLine delivered %d of %d lines; want a partial scan", seen, lines)
		}

		ctx3, cancel3 := context.WithCancel(context.Background())
		defer cancel3()
		out, err := StreamErrors(ctx3, &cancelAfter{r: strings.NewReader(content), cancel: cancel3, after: after}, 0, DefaultMaxLineBytes)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("StreamErrors err = %v, want context.Canceled", err)
		}
		_ = out
	})

	t.Run("uncancelled scan is unaffected", func(t *testing.T) {
		stats, err := StreamFilterFn(context.Background(), strings.NewReader(content), FilterOptions{}, DefaultMaxLineBytes, func(Match) error { return nil })
		if err != nil || stats.TotalLines != lines {
			t.Fatalf("stats = %+v err = %v, want %d lines", stats, err, lines)
		}
	})
}
