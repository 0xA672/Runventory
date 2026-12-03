// Package inspection filters log content and extracts likely error lines.
package inspection

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"regexp"
	"regexp/syntax"
	"strings"
	"sync"
	"unicode"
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
	// Literal, when set, is a metacharacter-free pattern that matches exactly
	// what Pattern matches. Callers may set it alongside Pattern; a plain byte
	// search is several times faster per line than the regexp engine.
	Literal []byte
	// Context is the number of lines kept before and after each match.
	Context int
	// MaxMatches caps how many matches are rendered. Zero means no cap.
	MaxMatches int
	// prefilter/literals are the byte forms used while scanning raw lines;
	// prefilterStr/literalStrs hold the same literals in string form for the
	// already-decoded path. Keeping both is what lets either matcher avoid a
	// per-line conversion: a []byte-to-string conversion in a call argument
	// escapes and allocates, which is exactly the cost these paths exist to avoid.
	prefilter    []byte
	prefilterStr string
	// literalStr is Literal in string form, derived by withPrefilter so the
	// already-decoded path never converts per line.
	literalStr string
	// literals is derived from Pattern by withPrefilter: when the pattern is
	// nothing but a top-level alternation of plain literals, matching reduces to
	// "the line contains one of these". Searching for a handful of known-bad
	// strings is the common CI case, and byte search beats the regexp engine.
	literals    [][]byte
	literalStrs []string
	// literalSet is an Aho-Corasick automaton over literals. When it fits the
	// size cap, one linear scan replaces one bytes.Contains pass per literal;
	// nil means the loop over literals is used instead.
	literalSet *automaton
	// derived records that withPrefilter has already run, which makes it
	// idempotent: the compiled automaton is not rebuilt per scan.
	derived bool
}

// maxAlternationLiterals bounds the extracted set. Each branch costs one byte
// search per line, so a pathological pattern is left to the engine rather than
// turned into an unbounded scan.
const maxAlternationLiterals = 32

// maxAutomatonNeedleBytes bounds the total literal bytes an automaton is built
// for. The transition table costs 512 bytes per state, so a few kilobytes of
// needles is the point where reusing per-literal byte searches wins; past it the
// loop stays and no large table is allocated per scan.
const maxAutomatonNeedleBytes = 4 << 10

// withPrefilter derives the cheap matchers once per search rather than once per
// line.
func (opt FilterOptions) withPrefilter() FilterOptions {
	// Idempotent: an already-derived value is returned unchanged, so a caller
	// can derive once per command and reuse it across every log it scans
	// instead of rebuilding the automaton per job.
	if opt.derived {
		return opt
	}
	opt.derived = true
	if len(opt.Literal) == 0 {
		// An empty Literal is not a pattern: bytes.Contains(line, []) is true
		// for every line, so treating it as "match everything" would turn a
		// caller's mistake into a silent full dump. FilterOptions is exported,
		// so this is normalized here as well as checked at the match sites.
		opt.Literal = nil
	}
	if opt.Literal != nil {
		// The decoded path needs a string form of a plain literal too. It is
		// derived here so matchText never converts per line.
		opt.literalStr = string(opt.Literal)
	}
	if opt.Literal != nil || opt.Pattern == nil {
		return opt
	}
	if lits := alternationLiterals(opt.Pattern); lits != nil {
		opt.literals = lits
		opt.literalStrs = make([]string, len(lits))
		total := 0
		for i, lit := range lits {
			opt.literalStrs[i] = string(lit)
			total += len(lit)
		}
		if total <= maxAutomatonNeedleBytes {
			opt.literalSet = buildAutomaton(lits, false)
		}
		return opt
	}
	if prefix := literalPrefix(opt.Pattern); len(prefix) > 0 {
		opt.prefilter = prefix
		opt.prefilterStr = string(prefix)
	}
	return opt
}

// Prepared returns a copy with the cheap matchers derived. It is idempotent, so
// a caller that scans many logs can build the prefilter and automaton once and
// pass the same value to every scan instead of paying for a rebuild per log.
// The zero value is also valid: every scan derives on demand when it was not
// prepared here.
func (opt FilterOptions) Prepared() FilterOptions { return opt.withPrefilter() }

// alternationLiterals returns the literal branches of a pattern that is exactly
// `a|b|c`, or nil when the pattern is anything else.
//
// The check is structural, not textual: the parsed regexp must be a top-level
// alternation whose branches are single literals with no case folding. That
// makes the rewrite an identity — such a pattern matches a line exactly when the
// line contains one of the branches — instead of a guess about the pattern's
// text. Anything with a group, an anchor, a class, a quantifier or a fold-case
// flag is declined and stays with the engine.
func alternationLiterals(re *regexp.Regexp) [][]byte {
	parsed, err := syntax.Parse(re.String(), syntax.Perl)
	if err != nil {
		return nil
	}
	if parsed.Op != syntax.OpAlternate || len(parsed.Sub) < 2 || len(parsed.Sub) > maxAlternationLiterals {
		return nil
	}
	literals := make([][]byte, 0, len(parsed.Sub))
	for _, branch := range parsed.Sub {
		if branch.Op != syntax.OpLiteral || branch.Flags&syntax.FoldCase != 0 || len(branch.Rune) == 0 {
			return nil
		}
		literals = append(literals, []byte(string(branch.Rune)))
	}
	return literals
}

// literalPrefix returns a literal that every match of re must contain, or nil
// when the pattern guarantees none. regexp documents LiteralPrefix as a string
// that must begin any match, so a line that does not contain it cannot match;
// scanning for it with bytes.Contains is vectorised and keeps the regexp engine
// off the overwhelming majority of lines in a large log. An empty prefix (an
// alternation of literals, an anchor, a leading class) yields nil and falls back
// to the engine, which is the only sound behaviour.
func literalPrefix(re *regexp.Regexp) []byte {
	prefix, _ := re.LiteralPrefix()
	if prefix == "" {
		return nil
	}
	return []byte(prefix)
}

// matchBytes reports whether a raw line matches the filter. With neither
// Pattern nor Literal set every line matches.
func (opt FilterOptions) matchBytes(line []byte) bool {
	switch {
	case len(opt.Literal) > 0:
		return bytes.Contains(line, opt.Literal)
	case opt.literalSet != nil:
		return opt.literalSet.Match(line)
	case opt.literals != nil:
		for _, literal := range opt.literals {
			if bytes.Contains(line, literal) {
				return true
			}
		}
		return false
	case opt.Pattern != nil:
		if len(opt.prefilter) > 0 && !bytes.Contains(line, opt.prefilter) {
			return false
		}
		return opt.Pattern.Match(line)
	default:
		return true
	}
}

// matchText is matchBytes for already-decoded lines.
func (opt FilterOptions) matchText(text string) bool {
	switch {
	case len(opt.Literal) > 0:
		if opt.literalStr == "" {
			// Defensive: a caller that skipped withPrefilter still gets a correct
			// answer, at the cost of the conversion it opted out of.
			return bytes.Contains([]byte(text), opt.Literal)
		}
		return strings.Contains(text, opt.literalStr)
	case opt.literalStrs != nil:
		for _, literal := range opt.literalStrs {
			if strings.Contains(text, literal) {
				return true
			}
		}
		return false
	case opt.Pattern != nil:
		if len(opt.prefilterStr) > 0 && !strings.Contains(text, opt.prefilterStr) {
			return false
		}
		return opt.Pattern.MatchString(text)
	default:
		return true
	}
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
	// were therefore evaluated on a prefix only: a match past the prefix is not
	// found. Zero for in-memory filtering, which has no such limit.
	TruncatedLines int
}

// Filter finds lines matching opt.Pattern. Without a pattern every line is
// reported as a match so callers can reuse the same rendering path.
func Filter(lines []Line, opt FilterOptions) FilterResult {
	opt = opt.withPrefilter()
	res := FilterResult{TotalLines: len(lines)}
	ctx := opt.Context
	if ctx < 0 {
		ctx = 0
	}
	for i, ln := range lines {
		if !opt.matchText(ln.Text) {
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

// gateNeedles is a superset of the literal fragments every pattern above must
// contain, compared ASCII case-insensitively. A line containing none of them
// cannot match any pattern, so findings extraction can skip twenty regular
// expressions for the overwhelming majority of CI output.
//
// Keeping this list a superset is a correctness invariant, not a heuristic:
// TestGateNeverSuppressesAMatch proves it against generated witnesses for every
// pattern, so adding a pattern without extending the gate fails a test instead
// of silently never firing.
//
// Redundant needles are folded into the shorter one that subsumes them
// ("::error", "npm err" and "error" are all covered by "err"; "timeout" and
// "timed out" by "time"), which keeps the automaton small.
var gateNeedles = [][]byte{
	[]byte("err"), // github-command, github-annotation, rust-diagnostic,
	//                          compiler-error, error-line, npm-error, dotnet-error
	[]byte("fail"),         // go-test-failure, go-test-package, assertion
	[]byte("pani"),         // go-panic (panic:)
	[]byte(".go:"),         // go-build
	[]byte("assert"),       // assertion
	[]byte("exited"),       // nonzero-exit
	[]byte("terminated"),   // nonzero-exit
	[]byte("***"),          // make-error
	[]byte("cmake"),        // cmake-error
	[]byte("exception"),    // java-exception
	[]byte("caused"),       // java-exception
	[]byte("segmentation"), // segfault
	[]byte("core dump"),    // segfault
	[]byte("time"),         // timeout, and "timed out"
	[]byte("process"),      // process-exit ("process completed with exit code")
}

// asciiFold maps every byte to its ASCII lower-case form. Bytes outside A-Z map
// to themselves, so non-ASCII UTF-8 is compared byte-for-byte.
var asciiFold = func() (t [256]byte) {
	for i := range t {
		c := byte(i)
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		t[i] = c
	}
	return t
}()

// automaton is an Aho-Corasick automaton: it decides "does this line contain
// any needle" in one linear pass with no allocation, which is what makes
// findings extraction scale to large logs.
//
// Transitions are indexed by the raw input byte (0-255). With fold set the
// automaton is built over folded bytes, so case-insensitivity costs nothing at
// scan time; user-supplied grep literals are case-sensitive and are built
// without folding. The table is dense: with a small needle set it is a few tens
// of kilobytes and stays in cache, which beats a sparse map lookup per byte.
type automaton struct {
	next  []uint16
	match []bool
}

const gateWidth = 256

// buildGateAutomaton compiles the case-insensitive gate needles.
func buildGateAutomaton(needles [][]byte) *automaton { return buildAutomaton(needles, true) }

// buildAutomaton compiles needles into an automaton. It runs once per needle
// set: from needsPatterns under sync.Once for the gate, and from withPrefilter
// once per user search.
func buildAutomaton(needles [][]byte, fold bool) *automaton {
	foldByte := func(b byte) byte {
		if fold {
			return asciiFold[b]
		}
		return b
	}
	// Build the trie over folded bytes, then widen it to raw-byte transitions:
	// row[c] and row[fold(c)] always resolve to the same state, so the scan
	// never has to fold the input.
	rows := []map[byte]uint16{{}}
	newState := func() uint16 {
		rows = append(rows, map[byte]uint16{})
		// Transitions are stored as uint16, so the state count is bounded by the
		// type rather than by either size cap. Stating it where it is enforced
		// turns a silent wraparound into a crash at the only place that can
		// produce it.
		if len(rows) > 1<<16 {
			panic("inspection: automaton exceeds the uint16 state space")
		}
		return uint16(len(rows) - 1)
	}
	final := []bool{false}
	for _, needle := range needles {
		state := uint16(0)
		for _, c := range needle {
			b := foldByte(c)
			nxt, ok := rows[state][b]
			if !ok {
				nxt = newState()
				rows[state][b] = nxt
				final = append(final, false)
			}
			state = nxt
		}
		final[state] = true
	}

	// Breadth-first failure links. gotoFn resolves a (state, folded byte) pair
	// with the automaton's usual semantics: follow failure links until a
	// transition exists, otherwise stay at the root.
	fail := make([]uint16, len(rows))
	gotoFn := func(state uint16, b byte) uint16 {
		for {
			if nxt, ok := rows[state][b]; ok {
				return nxt
			}
			if state == 0 {
				return 0
			}
			state = fail[state]
		}
	}
	queue := make([]uint16, 0, len(rows))
	for b := byte(0); ; b++ {
		if nxt, ok := rows[0][b]; ok {
			fail[nxt] = 0
			queue = append(queue, nxt)
		}
		if b == 255 {
			break
		}
	}
	for head := 0; head < len(queue); head++ {
		state := queue[head]
		// An accepting failure target makes this state accepting too: the
		// needle ends at a suffix of whatever path leads here.
		if final[fail[state]] {
			final[state] = true
		}
		for b := byte(0); ; b++ {
			if nxt, ok := rows[state][b]; ok {
				fail[nxt] = gotoFn(fail[state], b)
				queue = append(queue, nxt)
			}
			if b == 255 {
				break
			}
		}
	}

	// Flatten into a dense, raw-byte-indexed table.
	next := make([]uint16, len(rows)*gateWidth)
	for state := range rows {
		base := state * gateWidth
		for c := 0; c < gateWidth; c++ {
			next[base+c] = gotoFn(uint16(state), foldByte(byte(c)))
		}
	}
	return &automaton{next: next, match: final}
}

// Match reports whether line contains any needle, comparing bytes as the
// automaton was built (folded or exact).
func (a *automaton) Match(line []byte) bool {
	next, match := a.next, a.match
	state := 0
	for _, c := range line {
		state = int(next[state<<8|int(c)])
		if match[state] {
			return true
		}
	}
	return false
}

var (
	gateOnce sync.Once
	gate     *automaton
)

// needsPatterns reports whether line could match at least one pattern. It is a
// conservative prefilter: false means no pattern can match.
func needsPatterns(line []byte) bool {
	// pytest-failure is anchored (`^E\s{2,}\S`), which a substring gate cannot
	// express; its leading bytes are cheap to test directly.
	if len(line) > 2 && line[0] == 'E' && isSpaceByte(line[1]) && isSpaceByte(line[2]) {
		return true
	}
	gateOnce.Do(func() { gate = buildGateAutomaton(gateNeedles) })
	return gate.Match(line)
}

func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\v' || c == '\f' || c == '\r'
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
//
// It is byte-oriented: nextBytes returns a slice of the scanner's own buffer
// that is valid until the following call, so a full scan of a clean 16 MiB log
// allocates nothing per line. next is the string-returning form for callers
// that retain the text.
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

// next returns the next line as a string.
func (s *lineScanner) next() (string, bool, error) {
	line, truncated, err := s.nextBytes()
	if err != nil {
		return "", truncated, err
	}
	return string(line), truncated, nil
}

// nextBytes returns the next line without its trailing newline, whether it was
// truncated, and io.EOF when the input is exhausted. The returned slice is
// owned by the scanner and is only valid until the next call. A line exactly
// as long as max is not truncated; only content beyond max is lost.
func (s *lineScanner) nextBytes() ([]byte, bool, error) {
	s.buf = s.buf[:0]
	truncated := false
	sawBytes := false
	for {
		chunk, err := s.br.ReadSlice('\n')
		if len(chunk) > 0 {
			sawBytes = true
			// ReadSlice only includes the delimiter when it found one, and the
			// delimiter is not line content: it must not consume the line
			// budget, or a line of exactly max bytes would be reported short.
			body := chunk
			if err == nil {
				body = chunk[:len(chunk)-1]
				// Zero-copy fast path: the whole line already sits inside the
				// reader's buffer and nothing was accumulated yet, so hand it
				// back in place. The caller contract is the same — the slice is
				// only valid until the next call.
				if len(s.buf) == 0 && len(body) <= s.max {
					return body, false, nil
				}
			}
			if room := s.max - len(s.buf); room > 0 {
				if len(body) > room {
					s.buf = append(s.buf, body[:room]...)
					truncated = true
				} else {
					s.buf = append(s.buf, body...)
				}
			} else if len(body) > 0 {
				// Beyond the cap: keep consuming so the reader advances, but
				// hold nothing more than the bounded prefix.
				truncated = true
			}
		}
		switch {
		case err == nil:
			return s.buf, truncated, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			if !sawBytes {
				return nil, false, io.EOF
			}
			return s.buf, truncated, nil
		default:
			return nil, false, err
		}
	}
}

// lineRing keeps the last size lines in constant space.
//
// Each slot owns the bytes of one line, so buffering context costs no per-line
// allocation and no string conversion: text is materialized by snapshot only for
// lines that actually become before-context of a stored match. A slot's bytes
// are copied on push because the scanner's slice is only valid until its next
// call; snapshot copies again, so callers own what they receive.
type lineRing struct {
	buf  []ringSlot
	next int
	n    int
}

type ringSlot struct {
	text []byte
	num  int
}

// reset prepares the ring for size entries, reusing the previous backing array
// and each slot's buffer when they are large enough so repeated scans of many
// logs do not reallocate.
func (r *lineRing) reset(size int) {
	if size <= 0 {
		r.buf = r.buf[:0]
		r.next, r.n = 0, 0
		return
	}
	if cap(r.buf) >= size {
		r.buf = r.buf[:size]
	} else {
		r.buf = make([]ringSlot, size)
	}
	r.next, r.n = 0, 0
}

// pushBuf records one raw line, copying it into the slot's own buffer.
func (r *lineRing) pushBuf(number int, raw []byte) {
	if len(r.buf) == 0 {
		return
	}
	slot := &r.buf[r.next]
	slot.text = append(slot.text[:0], raw...)
	slot.num = number
	r.next = (r.next + 1) % len(r.buf)
	if r.n < len(r.buf) {
		r.n++
	}
}

// push records one already-decoded line.
func (r *lineRing) push(l Line) {
	if len(r.buf) == 0 {
		return
	}
	slot := &r.buf[r.next]
	slot.text = append(slot.text[:0], l.Text...)
	slot.num = l.Number
	r.next = (r.next + 1) % len(r.buf)
	if r.n < len(r.buf) {
		r.n++
	}
}

// snapshot returns the buffered lines oldest first, as owned strings.
func (r *lineRing) snapshot() []Line {
	if r.n == 0 {
		return nil
	}
	out := make([]Line, 0, r.n)
	start := (r.next - r.n + len(r.buf)) % len(r.buf)
	for i := 0; i < r.n; i++ {
		slot := &r.buf[(start+i)%len(r.buf)]
		out = append(out, Line{Number: slot.num, Text: string(slot.text)})
	}
	return out
}

// openMatch is one match still collecting after-context.
type openMatch struct {
	m         Match
	remaining int
}

// EachLine calls fn for every line of r without its trailing newline, stopping
// as soon as fn returns false or the input ends. truncated reports that the line
// exceeded maxLine and line holds only its prefix; the slice is reused between
// calls and must not be retained by fn.
//
// Unlike StreamFilter this does not count or keep anything, so a caller that
// only needs the first N lines reads no further than the line after the Nth.
func EachLine(r io.Reader, maxLine int, fn func(line []byte, truncated bool) bool) error {
	sc := newLineScanner(r, maxLine)
	for {
		line, truncated, err := sc.nextBytes()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if !fn(line, truncated) {
			return nil
		}
	}
}

// FilterStats is what a streaming search reports without retaining matches, so
// its memory is bounded no matter how many matches a log contains.
type FilterStats struct {
	TotalLines     int
	MatchCount     int
	CapApplied     bool
	TruncatedLines int
}

// StreamFilterFn is StreamFilter with each match delivered as soon as its
// after-context window closes (or at EOF), so a caller that renders matches as
// they arrive holds only the context window in memory regardless of match count.
// This is what makes `--grep` without a limit independent of log size.
//
// Patterns are matched per line, which is also how output is reported
// (`job:line:`), so a pattern relying on embedded newlines will not match.
// Returning an error from emit stops the scan and returns it with the counts
// accumulated so far.
func StreamFilterFn(r io.Reader, opt FilterOptions, maxLine int, emit func(Match) error) (FilterStats, error) {
	opt = opt.withPrefilter()
	var stats FilterStats
	ctx := opt.Context
	if ctx < 0 {
		ctx = 0
	}
	sc := newLineScanner(r, maxLine)
	var (
		ring    lineRing
		pending []openMatch
		stored  int
	)
	ring.reset(ctx)

	for {
		raw, truncated, err := sc.nextBytes()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return stats, err
		}
		stats.TotalLines++
		if truncated {
			stats.TruncatedLines++
		}
		number := stats.TotalLines

		// A line is converted from bytes to a string at most once, and only
		// when the match being emitted or collected needs it. Context lines stay
		// bytes in the ring and are only materialized when a match adopts them.
		var (
			text      string
			converted bool
		)
		asText := func() string {
			if !converted {
				text = string(raw)
				converted = true
			}
			return text
		}

		// Deliver this line to matches still collecting after-context. Entries
		// that finish are emitted in match order; compaction keeps the scan
		// O(context) rather than O(lines x matches).
		if len(pending) > 0 {
			v := asText()
			k := 0
			for i := range pending {
				pending[i].m.After = append(pending[i].m.After, Line{Number: number, Text: v})
				pending[i].remaining--
				if pending[i].remaining > 0 {
					if k != i {
						pending[k] = pending[i]
					}
					k++
					continue
				}
				if err := emit(pending[i].m); err != nil {
					return stats, err
				}
			}
			pending = pending[:k]
		}

		if opt.matchBytes(raw) {
			stats.MatchCount++
			if opt.MaxMatches > 0 && stored >= opt.MaxMatches {
				stats.CapApplied = true
			} else {
				stored++
				m := Match{
					Line:   number,
					Text:   asText(),
					Before: ring.snapshot(),
				}
				if ctx > 0 {
					pending = append(pending, openMatch{m: m, remaining: ctx})
				} else if err := emit(m); err != nil {
					return stats, err
				}
			}
		}
		if ctx > 0 {
			ring.pushBuf(number, raw)
		}
	}
	// A match near EOF keeps whatever after-context the log actually had.
	for i := range pending {
		if err := emit(pending[i].m); err != nil {
			return stats, err
		}
	}
	return stats, nil
}

// StreamFilter scans r line by line and returns the result Filter produces for
// the same content, while holding only the context window in memory. This is
// what keeps inspection independent of log size.
//
// It retains every match, so callers that can render incrementally should use
// StreamFilterFn instead: with no cap, a permissive pattern over a huge log would
// otherwise grow the result set with the match count.
func StreamFilter(r io.Reader, opt FilterOptions, maxLine int) (FilterResult, error) {
	var res FilterResult
	stats, err := StreamFilterFn(r, opt, maxLine, func(m Match) error {
		res.Matches = append(res.Matches, m)
		return nil
	})
	res.TotalLines = stats.TotalLines
	res.MatchCount = stats.MatchCount
	res.CapApplied = stats.CapApplied
	res.TruncatedLines = stats.TruncatedLines
	return res, err
}

// trimEqual reports whether trimming whitespace from text yields want, without
// allocating. Findings are stored with strings.TrimSpace, so this comparison
// must use the same Unicode definition: trimming only ASCII would leave a
// U+00A0 or U+2028 terminator in place and let a consecutive duplicate through,
// which is exactly the invariant the duplicate collapse promises.
func trimEqual(want string, text []byte) bool {
	start, end := 0, len(text)
	for start < end {
		c := text[start]
		if c < utf8.RuneSelf {
			if !isSpaceByte(c) {
				break
			}
			start++
			continue
		}
		r, size := utf8.DecodeRune(text[start:end])
		if (r == utf8.RuneError && size <= 1) || !unicode.IsSpace(r) {
			break
		}
		start += size
	}
	for end > start {
		c := text[end-1]
		if c < utf8.RuneSelf {
			if !isSpaceByte(c) {
				break
			}
			end--
			continue
		}
		// Walk back to the start of the final rune before deciding.
		from := end - 1
		for from > start && text[from]&0xc0 == 0x80 {
			from--
		}
		r, size := utf8.DecodeRune(text[from:end])
		if (r == utf8.RuneError && size <= 1) || !unicode.IsSpace(r) {
			break
		}
		end = from
	}
	trimmed := text[start:end]
	if len(trimmed) != len(want) {
		return false
	}
	for i := range trimmed {
		if trimmed[i] != want[i] {
			return false
		}
	}
	return true
}

// StreamErrors is the streaming form of error extraction: one pass, bounded
// memory, the same findings as ExtractErrors.
//
// The scan is byte-oriented and gated: a line that cannot contain any pattern
// costs one pass of a short substring search instead of twenty regular
// expression evaluations, and a line that matches is converted to a string only
// once, when a finding is recorded.
func StreamErrors(r io.Reader, max, maxLine int) ([]Finding, error) {
	if max <= 0 {
		max = 200
	}
	sc := newLineScanner(r, maxLine)
	var out []Finding
	line := 0
	for {
		text, _, err := sc.nextBytes()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		line++
		if !needsPatterns(text) {
			continue
		}
		for _, p := range patterns {
			if !p.re.Match(text) {
				continue
			}
			// Collapse consecutive identical findings (common in retry loops).
			// The trimmed text is built once, only after the duplicate check
			// has had a chance to reject without allocating.
			if n := len(out); n > 0 && trimEqual(out[n-1].Text, text) {
				break
			}
			out = append(out, Finding{Kind: p.kind, Line: line, Text: strings.TrimSpace(string(text))})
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
		raw, _, err := sc.nextBytes()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		line++
		// pushBuf copies the scanner's borrowed slice, which is what lets the
		// scan avoid a string per line it is only going to discard.
		ring.pushBuf(line, raw)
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
