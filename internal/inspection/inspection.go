// Package inspection filters log content and extracts likely error lines.
package inspection

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"regexp"
	"regexp/syntax"
	"strings"
	"sync"
	"sync/atomic"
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
//
// The content is copied to a string once (the caller's buffer is not aliased,
// so a later mutation of content cannot corrupt the returned Text), and every
// line's Text is a substring of that single copy. Counting newlines first sizes
// the result exactly, so the split neither grows the slice nor builds the
// intermediate []string of headers that strings.Split would. The zero-copy
// unsafe.String variant is deliberately not used: it would alias the caller's
// buffer, and the in-memory path is second-order to the streaming path the CLI
// uses, so the safety is worth more than the one copy.
func SplitLines(content []byte) []Line {
	if len(content) == 0 {
		return nil
	}
	s := string(content)
	n := bytes.Count(content, newlineByte)
	if content[len(content)-1] != '\n' {
		n++
	}
	lines := make([]Line, 0, n)
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			lines = append(lines, Line{Number: len(lines) + 1, Text: s[start:i]})
			start = i + 1
		}
	}
	if start < len(s) {
		lines = append(lines, Line{Number: len(lines) + 1, Text: s[start:]})
	}
	return lines
}

// FilterOptions controls a text search.
type FilterOptions struct {
	// Pattern is the matcher. When Literal is also set, Literal is the matcher
	// and Pattern is ignored, so the two must mean the same thing.
	Pattern *regexp.Regexp
	// Literal, when non-empty, is THE matcher: it must match exactly the lines
	// Pattern matches, and Pattern is then ignored. A plain byte search is
	// several times faster per line than the regexp engine, which is why
	// callers set it alongside Pattern. withPrefilter verifies the equivalence
	// (Pattern must be the quoted form of Literal) and drops a Literal that is
	// not what Pattern means, rather than trusting it.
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
	// literalOnly records that Pattern is exactly a plain literal: regexp's
	// LiteralPrefix reported complete, so every match is precisely prefilter and
	// "line matches" reduces to "line contains prefilter". The engine is then
	// never run. It is derived only from the compiled LiteralPrefix bool, never
	// from the firstLiteral fallback, which carries no completeness guarantee.
	literalOnly bool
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
// for. The transition table costs 512 bytes per state and the build about 18µs
// per state, while the per-literal loop it replaces costs roughly 2µs per
// 100-byte line for 32 literals drawn from the log's own alphabet. Measured on
// 100-byte lines, 32 literals: the automaton pays for its build after ~1k
// lines at 128 bytes of needles, ~4k at 512 and ~11k at 1 KiB, while 4 KiB
// costs a 2 MiB table and a ~70ms build. 1 KiB is the point where the loop
// wins for anything but a very large log; past it no table is allocated.
const maxAutomatonNeedleBytes = 1 << 10

// ctxCheckInterval is how many lines a scan processes between context checks.
// Checking every line is not free: a cancelable context's Err takes a lock, so
// the check is amortized over 256 lines. That is far below the point where a
// Ctrl-C would be noticed and a small fraction of one line's matching cost.
const ctxCheckInterval = 256

// ctxDone reports ctx's error at most once every ctxCheckInterval lines. n is
// the 1-based number of the line just read; callers also check ctx once before
// the first read, so an already-cancelled scan does no work.
func ctxDone(ctx context.Context, n int) error {
	if n&(ctxCheckInterval-1) == 0 {
		return ctx.Err()
	}
	return nil
}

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
	if opt.Literal != nil && opt.Pattern != nil {
		// Literal overrides Pattern, so it must be what Pattern means. The
		// sound check is that Pattern is exactly the quoted form of Literal:
		// then the regexp matches Literal as plain text, which is what the
		// byte search does. Anything else (a literal that is merely the
		// pattern's prefix, or one branch of an alternation) is not
		// equivalent, so drop it and let the engine decide.
		if opt.Pattern.String() != regexp.QuoteMeta(string(opt.Literal)) {
			opt.Literal = nil
		}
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
	// A pattern that is exactly a plain literal ("error", "timeout", "npm ERR!")
	// matches a line precisely when the line contains that literal: regexp
	// documents LiteralPrefix's complete bool as "the literal comprises the
	// entire regular expression". Trusting only that bool (not the firstLiteral
	// fallback below, which merely finds a required prefix) lets the match path
	// skip the engine entirely — the single-literal analog of the alternation
	// rewrite above, and the common grep shape.
	if prefix, complete := opt.Pattern.LiteralPrefix(); complete && prefix != "" {
		opt.prefilter = []byte(prefix)
		opt.prefilterStr = prefix
		opt.literalOnly = true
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
// off the overwhelming majority of lines in a large log.
//
// LiteralPrefix is empty for a pattern that begins with an assertion (^step):
// the compiled program starts with the zero-width anchor, not with a rune. An
// assertion contributes no text, so skipping leading assertions and taking the
// first text-bearing element keeps the guarantee. Everything else that pins no
// byte sequence (an alternation of literals, a leading class, a case-folded
// literal, an optional element) yields nil and falls back to the engine, which
// is the only sound behaviour.
func literalPrefix(re *regexp.Regexp) []byte {
	if prefix, _ := re.LiteralPrefix(); prefix != "" {
		return []byte(prefix)
	}
	// Parse with the flags regexp.Compile uses, so the tree is the one the
	// engine compiled. A compiled regexp cannot fail to parse; nil keeps the
	// result sound if that ever changes.
	parsed, err := syntax.Parse(re.String(), syntax.Perl)
	if err != nil {
		return nil
	}
	return firstLiteral(parsed)
}

// firstLiteral returns a literal that every match of re must contain: the
// required literal of its first text-bearing element. It is nil for anything
// whose matched text is not pinned to a byte sequence.
func firstLiteral(re *syntax.Regexp) []byte {
	switch re.Op {
	case syntax.OpLiteral:
		if re.Flags&syntax.FoldCase != 0 {
			// (?i) can match a different byte sequence than the literal.
			return nil
		}
		return []byte(string(re.Rune))
	case syntax.OpCapture:
		return firstLiteral(re.Sub[0])
	case syntax.OpConcat:
		for _, sub := range re.Sub {
			if isZeroWidth(sub.Op) {
				continue
			}
			// A concat's pieces are contiguous, so whatever the first
			// text-bearing piece must contain, the whole match contains.
			return firstLiteral(sub)
		}
		return nil
	case syntax.OpPlus:
		return firstLiteral(re.Sub[0])
	case syntax.OpRepeat:
		if re.Min >= 1 {
			return firstLiteral(re.Sub[0])
		}
	}
	return nil
}

// isZeroWidth reports whether an operator matches the empty string only, and
// so contributes no text a literal could be required from.
func isZeroWidth(op syntax.Op) bool {
	switch op {
	case syntax.OpEmptyMatch, syntax.OpBeginLine, syntax.OpEndLine,
		syntax.OpBeginText, syntax.OpEndText,
		syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		return true
	}
	return false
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
		if opt.literalOnly {
			// The pattern is exactly this literal, so containing it is the match.
			return true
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
	case opt.literalSet != nil:
		return opt.literalSet.MatchString(text)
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
		if opt.literalOnly {
			return true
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
//
// ctx must not be nil. A cancelled scan returns the matches found so far
// together with ctx.Err(), so a caller can never mistake a partial result for a
// complete one.
func Filter(ctx context.Context, lines []Line, opt FilterOptions) (FilterResult, error) {
	opt = opt.withPrefilter()
	res := FilterResult{TotalLines: len(lines)}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	window := opt.Context
	if window < 0 {
		window = 0
	}
	for i, ln := range lines {
		if err := ctxDone(ctx, i+1); err != nil {
			return res, err
		}
		if !opt.matchText(ln.Text) {
			continue
		}
		res.MatchCount++
		if opt.MaxMatches > 0 && len(res.Matches) >= opt.MaxMatches {
			res.CapApplied = true
			continue
		}
		from := i - window
		if from < 0 {
			from = 0
		}
		to := i + window
		if to > len(lines)-1 {
			to = len(lines) - 1
		}
		m := Match{Line: ln.Number, Text: ln.Text}
		m.Before = append(m.Before, lines[from:i]...)
		m.After = append(m.After, lines[i+1:to+1]...)
		res.Matches = append(res.Matches, m)
	}
	return res, nil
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
//
// A needle for a (?i) pattern must avoid the letters s and k: Go's (?i) is
// Unicode case folding, so ſ (U+017F) folds to s and the Kelvin sign (U+212A)
// folds to k, but the gate folds ASCII only. A needle starting with s or k
// would be byte-absent from a line the pattern matches (for example
// "ſegmentation fault"), and the gate would suppress a real finding. Every
// (?i)-pattern needle below is chosen from letters whose fold orbit is
// ASCII-only; TestGateNeverSuppressesFoldVariants proves it.
var gateNeedles = [][]byte{
	[]byte("err"), // github-command, github-annotation, rust-diagnostic,
	//                          compiler-error, error-line, npm-error, dotnet-error
	[]byte("fail"),       // go-test-failure, go-test-package, assertion ("failed")
	[]byte("pani"),       // go-panic (panic:)
	[]byte(".go:"),       // go-build
	[]byte("exited"),     // nonzero-exit
	[]byte("terminated"), // nonzero-exit
	[]byte("***"),        // make-error
	[]byte("cmake"),      // cmake-error
	[]byte("exception"),  // java-exception
	[]byte("caused"),     // java-exception
	[]byte("egment"),     // segfault ("segmentation fault")
	[]byte("core dump"),  // segfault
	[]byte("time"),       // timeout, and "timed out"
	[]byte("completed"),  // process-exit ("process completed with exit code")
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
	// Exactly one table is populated. next8 halves the footprint (and doubles
	// the states per cache line) when the automaton has at most 256 states,
	// which the gate always does; larger user automata use next16. Both are
	// indexed by raw input byte, so a scan never folds at run time.
	next8  []uint8
	next16 []uint16
	match  []bool
	// ids[state] has bit i set when needle i ends at that state, directly or
	// through a failure link. It lets a scan learn which needles a line
	// contains, not only whether it contains any.
	ids []uint32
	// all is the union of every needle bit. Once a MatchIDs scan has collected
	// all of them, no later byte can change the result, so it stops early.
	all uint32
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
	if len(needles) > 32 {
		// One bit per needle in a uint32: both callers (the gate and the
		// alternation prefilter, capped by maxAlternationLiterals) stay under
		// this, so exceeding it is a programming error rather than an input.
		panic("inspection: more automaton needles than id bits")
	}
	final := []bool{false}
	ids := []uint32{0}
	for i, needle := range needles {
		state := uint16(0)
		for _, c := range needle {
			b := foldByte(c)
			nxt, ok := rows[state][b]
			if !ok {
				nxt = newState()
				rows[state][b] = nxt
				final = append(final, false)
				ids = append(ids, 0)
			}
			state = nxt
		}
		final[state] = true
		ids[state] |= 1 << uint(i)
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
		ids[state] |= ids[fail[state]]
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

	// Flatten into a dense table over the folded alphabet in O(states*256):
	// each row is the trie's own transitions filled in from the failure row,
	// which BFS order guarantees is already complete. This replaces walking the
	// failure chain per (state, byte), whose cost grew with chain depth.
	fnext := make([]uint16, len(rows)*gateWidth)
	for c := 0; c < gateWidth; c++ {
		// A missing root transition stays at the root (state 0), which is the
		// map's zero value; no real transition targets state 0.
		fnext[c] = rows[0][byte(c)]
	}
	for _, state := range queue {
		base := int(state) * gateWidth
		fbase := int(fail[state]) * gateWidth
		for c := 0; c < gateWidth; c++ {
			if nxt, ok := rows[state][byte(c)]; ok {
				fnext[base+c] = nxt
			} else {
				fnext[base+c] = fnext[fbase+c]
			}
		}
	}
	// Widen folded transitions to raw-byte indexing: row[c] and row[fold(c)]
	// resolve to the same state, so the scan never folds the input.
	raw := fnext
	if fold {
		raw = make([]uint16, len(rows)*gateWidth)
		for state := range rows {
			base := state * gateWidth
			for c := 0; c < gateWidth; c++ {
				raw[base+c] = fnext[base+int(foldByte(byte(c)))]
			}
		}
	}
	var all uint32
	for _, m := range ids {
		all |= m
	}
	a := &automaton{match: final, ids: ids, all: all}
	if len(rows) <= 1<<8 {
		// State indices 0..255 fit a byte; halve the table's footprint.
		a.next8 = make([]uint8, len(raw))
		for i, v := range raw {
			a.next8[i] = uint8(v)
		}
	} else {
		a.next16 = raw
	}
	return a
}

// Match reports whether line contains any needle, comparing bytes as the
// automaton was built (folded or exact). The table width is chosen once, outside
// the byte loop, so the hot path is a single indexed load per byte.
func (a *automaton) Match(line []byte) bool {
	match := a.match
	if a.next8 != nil {
		next := a.next8
		state := 0
		for _, c := range line {
			state = int(next[state<<8|int(c)])
			if match[state] {
				return true
			}
		}
		return false
	}
	next := a.next16
	state := 0
	for _, c := range line {
		state = int(next[state<<8|int(c)])
		if match[state] {
			return true
		}
	}
	return false
}

// MatchString is Match for an already-decoded line, with no allocation and no
// conversion: it scans the string's bytes exactly as Match scans a byte slice.
func (a *automaton) MatchString(s string) bool {
	match := a.match
	if a.next8 != nil {
		next := a.next8
		state := 0
		for i := 0; i < len(s); i++ {
			state = int(next[state<<8|int(s[i])])
			if match[state] {
				return true
			}
		}
		return false
	}
	next := a.next16
	state := 0
	for i := 0; i < len(s); i++ {
		state = int(next[state<<8|int(s[i])])
		if match[state] {
			return true
		}
	}
	return false
}

// MatchIDs returns the set of needles line contains, as a bit mask: bit i is
// set when needle i ends anywhere in the line. A later needle may matter even
// once an earlier one matched, so the scan runs to the end of the line — unless
// every needle the automaton knows has already been seen, after which no byte
// can change the mask and the scan stops.
func (a *automaton) MatchIDs(line []byte) uint32 {
	ids, all := a.ids, a.all
	var hit uint32
	if a.next8 != nil {
		next := a.next8
		state := 0
		for _, c := range line {
			state = int(next[state<<8|int(c)])
			hit |= ids[state]
			if hit == all {
				break
			}
		}
		return hit
	}
	next := a.next16
	state := 0
	for _, c := range line {
		state = int(next[state<<8|int(c)])
		hit |= ids[state]
		if hit == all {
			break
		}
	}
	return hit
}

var (
	gateOnce sync.Once
	gate     *automaton
)

// needsPatterns reports whether line could match at least one pattern. It is a
// conservative prefilter: false means no pattern can match.
func needsPatterns(line []byte) bool { return gateMask(line) != 0 }

// allNeedles is the mask that excludes nothing. A pattern with no literal a
// needle can be credited to gets it, so it runs whenever the gate passes at all.
const allNeedles = ^uint32(0)

// gateMask returns the set of gate needles line contains. It is zero only when
// no pattern can match; otherwise a pattern whose required-needle mask does not
// intersect it can still be skipped, so the gate selects which patterns run and
// not only whether any does.
func gateMask(line []byte) uint32 {
	// pytest-failure is anchored (`^E\s{2,}\S`), which a substring gate cannot
	// express; its leading bytes are cheap to test directly.
	if len(line) > 2 && line[0] == 'E' && isSpaceByte(line[1]) && isSpaceByte(line[2]) {
		return allNeedles
	}
	gateOnce.Do(func() { gate = buildGateAutomaton(gateNeedles) })
	return gate.MatchIDs(line)
}

var (
	patternMaskOnce sync.Once
	patternMasks    []uint32
)

// initPatternMasks derives, for every pattern, the needles a line must contain
// for the pattern to have any chance of matching. A pattern whose mask does not
// intersect the line's needle set is skipped without running its regexp.
func initPatternMasks() {
	masks := make([]uint32, len(patterns))
	for i, p := range patterns {
		masks[i] = allNeedles
		tree, err := syntax.Parse(p.re.String(), syntax.Perl)
		if err != nil {
			continue
		}
		if m := requiredNeedleMask(tree, gateNeedles); m != 0 {
			masks[i] = m
		}
	}
	patternMasks = masks
}

// requiredNeedleMask returns the needles that every match of re must contain
// (compared ASCII case-insensitively, as the gate does), or 0 when the pattern
// pins no such literal.
//
// The derivation is structural, from the parsed regexp, so it cannot drift from
// the pattern the way a hand-written table can:
//   - a literal is required text, and a case-folded literal is still found by
//     the gate because it folds ASCII — except that Go's (?i) also folds ſ and
//     the Kelvin sign, so a needle containing s or k is never credited to a
//     folded literal;
//   - a concat contains every element's text, so the union of its elements'
//     needles is required;
//   - an alternation needs one branch to match, so the union of the branch
//     needles is required — unless a branch pins nothing, in which case the
//     whole pattern is unrestricted.
func requiredNeedleMask(re *syntax.Regexp, needles [][]byte) uint32 {
	switch re.Op {
	case syntax.OpLiteral:
		folded := re.Flags&syntax.FoldCase != 0
		lit := asciiLower(string(re.Rune))
		var m uint32
		for i, needle := range needles {
			if folded && bytes.ContainsAny(needle, "sk") {
				continue
			}
			if strings.Contains(lit, asciiLower(string(needle))) {
				m |= 1 << uint(i)
			}
		}
		return m
	case syntax.OpCapture:
		return requiredNeedleMask(re.Sub[0], needles)
	case syntax.OpConcat:
		var m uint32
		for _, sub := range re.Sub {
			m |= requiredNeedleMask(sub, needles)
		}
		return m
	case syntax.OpAlternate:
		var m uint32
		for _, sub := range re.Sub {
			sub := requiredNeedleMask(sub, needles)
			if sub == 0 {
				return 0
			}
			m |= sub
		}
		return m
	case syntax.OpPlus:
		return requiredNeedleMask(re.Sub[0], needles)
	case syntax.OpRepeat:
		if re.Min >= 1 {
			return requiredNeedleMask(re.Sub[0], needles)
		}
	}
	return 0
}

// asciiLower lower-cases the ASCII letters of s and leaves every other byte
// alone, which is exactly what the gate's folding sees.
func asciiLower(s string) string {
	b := []byte(s)
	for i := range b {
		b[i] = asciiFold[b[i]]
	}
	return string(b)
}

// isSpaceByte reports ASCII whitespace. It includes \v, which Go's \s does
// not, so the pytest gate (which uses it) is conservative: it may let a line
// through that the pattern would reject, never the reverse. Do not "tidy" it
// to match \s, or the gate could become a false negative.
func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\v' || c == '\f' || c == '\r'
}

// ExtractErrors returns heuristic error indicators with their line numbers and
// applies a cap so a pathological log cannot dominate a report.
//
// It is the in-memory form of StreamErrors and exists for callers that already
// hold the content; report building streams instead.
func ExtractErrors(ctx context.Context, content []byte, max int) ([]Finding, error) {
	return StreamErrors(ctx, bytes.NewReader(content), max, DefaultMaxLineBytes)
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
//
// ctx must not be nil; it is checked every ctxCheckInterval lines and the
// scan returns ctx.Err() when it is cancelled.
func EachLine(ctx context.Context, r io.Reader, maxLine int, fn func(line []byte, truncated bool) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sc := newLineScanner(r, maxLine)
	n := 0
	for {
		line, truncated, err := sc.nextBytes()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		n++
		if err := ctxDone(ctx, n); err != nil {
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
func StreamFilterFn(ctx context.Context, r io.Reader, opt FilterOptions, maxLine int, emit func(Match) error) (FilterStats, error) {
	opt = opt.withPrefilter()
	var stats FilterStats
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	window := opt.Context
	if window < 0 {
		window = 0
	}
	sc := newLineScanner(r, maxLine)
	var (
		ring    lineRing
		pending []openMatch
		stored  int
	)
	ring.reset(window)
	if window > 0 {
		// Matches closer together than the context window are open at once, so
		// the slice is sized for that up front instead of growing per match.
		pending = make([]openMatch, 0, window)
	}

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
		if err := ctxDone(ctx, number); err != nil {
			return stats, err
		}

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
				if window > 0 {
					pending = append(pending, openMatch{m: m, remaining: window})
				} else if err := emit(m); err != nil {
					return stats, err
				}
			}
		}
		if window > 0 {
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
func StreamFilter(ctx context.Context, r io.Reader, opt FilterOptions, maxLine int) (FilterResult, error) {
	var res FilterResult
	stats, err := StreamFilterFn(ctx, r, opt, maxLine, func(m Match) error {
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

// ErrorsStats is what an extraction scan reports alongside its findings, so a
// caller can tell a genuinely clean log from one whose long lines were only
// matched on a prefix.
type ErrorsStats struct {
	// TotalLines is the number of lines scanned (a prefix of the log when the
	// scan stopped early at the cap or on cancellation).
	TotalLines int
	// TruncatedLines counts lines longer than the line limit, which were
	// therefore evaluated on a prefix only: an error past the prefix is not
	// found. A report that says "no errors" on a log full of such lines would be
	// misleading without this count.
	TruncatedLines int
}

// StreamErrors is the streaming form of error extraction: one pass, bounded
// memory, the same findings as ExtractErrors. It discards the scan stats; use
// StreamErrorsWithStats when truncation must be surfaced (the report path does).
func StreamErrors(ctx context.Context, r io.Reader, max, maxLine int) ([]Finding, error) {
	out, _, err := StreamErrorsWithStats(ctx, r, max, maxLine)
	return out, err
}

// StreamErrorsWithStats is StreamErrors and also reports how many lines were
// scanned and how many were truncated, so a "no errors found" conclusion can be
// qualified when long lines hid content from the matcher.
//
// The scan is byte-oriented and gated: a line that cannot contain any pattern
// costs one pass of a short substring search instead of twenty regular
// expression evaluations, a line that can only contain some of them runs only
// those, and a line that matches is converted to a string only once, when a
// finding is recorded.
func StreamErrorsWithStats(ctx context.Context, r io.Reader, max, maxLine int) ([]Finding, ErrorsStats, error) {
	if max <= 0 {
		max = 200
	}
	var stats ErrorsStats
	if err := ctx.Err(); err != nil {
		return nil, stats, err
	}
	patternMaskOnce.Do(initPatternMasks)
	sc := newLineScanner(r, maxLine)
	out, lines, truncated, err := scanErrorLines(ctx, sc, 1, max, nil)
	stats.TotalLines = lines
	stats.TruncatedLines = truncated
	return out, stats, err
}

// scanErrorLines runs the gated extraction over sc's lines, numbering them from
// base (the 1-based number of the scanner's first line), appending findings to
// out. max caps the findings (max <= 0 means uncapped). It returns the findings,
// the number of lines scanned, the number truncated, and any error. It is the
// shared core of the serial and chunked extraction paths, so the two cannot
// drift in what they match or how they collapse consecutive duplicates.
func scanErrorLines(ctx context.Context, sc *lineScanner, base, max int, out []Finding) ([]Finding, int, int, error) {
	masks := patternMasks
	line, truncated := 0, 0
	for {
		text, trunc, err := sc.nextBytes()
		if errors.Is(err, io.EOF) {
			return out, line, truncated, nil
		}
		if err != nil {
			return out, line, truncated, err
		}
		line++
		if trunc {
			truncated++
		}
		if err := ctxDone(ctx, line); err != nil {
			return out, line, truncated, err
		}
		// One pass of the automaton yields the needles present, and each pattern
		// only runs when one of the needles it requires is among them. Most CI
		// lines contain none and cost a single short scan; a line containing
		// "time" runs one regexp, not twenty.
		hit := gateMask(text)
		if hit == 0 {
			continue
		}
		for i, p := range patterns {
			if hit&masks[i] == 0 {
				continue
			}
			if !p.re.Match(text) {
				continue
			}
			// Collapse consecutive identical findings (common in retry loops).
			// The trimmed text is built once, only after the duplicate check
			// has had a chance to reject without allocating.
			if n := len(out); n > 0 && trimEqual(out[n-1].Text, text) {
				break
			}
			out = append(out, Finding{Kind: p.kind, Line: base + line - 1, Text: strings.TrimSpace(string(text))})
			break
		}
		if max > 0 && len(out) >= max {
			return out, line, truncated, nil
		}
	}
}

// parallelErrorsMinBytes is the size below which extraction scans serially:
// goroutines, the split and the ordered merge cost more than they save on a
// small log. With a cached index the split is a few small reads, so the fan-out
// pays for itself from a few megabytes up. It is a variable so tests can lower
// it and exercise the parallel path on small logs.
var parallelErrorsMinBytes int64 = 4 << 20

// StreamErrorsParallel is StreamErrorsWithStats for a large log that can be read
// at random offsets. It splits the log into line-aligned chunks (consulting the
// cached index when present), scans each chunk on its own goroutine with the
// same gated core the serial path uses, and merges the findings in chunk order.
//
// The result is identical to StreamErrors by construction: chunks tile the file
// on line boundaries and carry global line numbers, the only cross-chunk
// semantic — the consecutive-duplicate collapse — is re-applied at each seam,
// and the cap is applied to the merged, ordered stream so it is deterministic.
// Below parallelErrorsMinBytes, with parts <= 1, or when the split yields a
// single chunk, it scans serially.
//
// Cancellation and read errors return the findings accumulated so far (a prefix
// of the serial result) together with the error, matching the package contract.
// r must be safe for concurrent ReadAt (an *os.File is).
func StreamErrorsParallel(ctx context.Context, r io.ReaderAt, size int64, parts, max, maxLine int, index []LineIndexEntry) ([]Finding, ErrorsStats, error) {
	if max <= 0 {
		max = 200
	}
	var stats ErrorsStats
	if err := ctx.Err(); err != nil {
		return nil, stats, err
	}
	if parts <= 1 || size < parallelErrorsMinBytes {
		return StreamErrorsWithStats(ctx, io.NewSectionReader(r, 0, size), max, maxLine)
	}
	patternMaskOnce.Do(initPatternMasks)
	chunks, err := SplitChunksIndexed(ctx, r, size, parts, index)
	if err != nil {
		return nil, stats, err
	}
	if len(chunks) < 2 {
		return StreamErrorsWithStats(ctx, io.NewSectionReader(r, 0, size), max, maxLine)
	}

	type chunkResult struct {
		findings  []Finding
		lines     int
		truncated int
		err       error
	}
	results := make([]chunkResult, len(chunks))
	// published[i] holds len(findings)+1 once worker i finishes, 0 while running.
	published := make([]atomic.Int64, len(chunks))
	ctxs := make([]context.Context, len(chunks))
	cancels := make([]context.CancelFunc, len(chunks))
	for i := range chunks {
		ctxs[i], cancels[i] = context.WithCancel(ctx)
	}
	// A completed raw prefix can lose at most one finding per seam to the
	// duplicate collapse, so once it reaches max+parts the deduped merge is
	// guaranteed to hit the cap before any later chunk: those chunks' findings
	// are all beyond the cutoff and their scans can be stopped. The margin keeps
	// the abort sound without tracking dedup across goroutines.
	abortAt := int64(max + len(chunks))
	var wg sync.WaitGroup
	for i := range chunks {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer cancels[i]()
			section := io.NewSectionReader(r, chunks[i].Offset, chunks[i].Length)
			sc := newLineScanner(section, maxLine)
			f, lines, trunc, err := scanErrorLines(ctxs[i], sc, chunks[i].FirstLine, 0, nil)
			results[i] = chunkResult{findings: f, lines: lines, truncated: trunc, err: err}
			published[i].Store(int64(len(f)) + 1)
			// Stop later chunks whose entire preceding prefix is complete and
			// already past the cap. The condition is monotonic, so racing
			// workers cancelling the same chunk is harmless.
			for j := i + 1; j < len(chunks); j++ {
				var sum int64
				complete := true
				for k := 0; k < j; k++ {
					v := published[k].Load()
					if v == 0 {
						complete = false
						break
					}
					sum += v - 1
				}
				if complete && sum >= abortAt {
					cancels[j]()
				}
			}
		}(i)
	}
	wg.Wait()

	var out []Finding
	var totalLines, totalTrunc int
	var mergeErr error
	for i := range chunks {
		if len(out) >= max {
			break
		}
		res := results[i]
		out = appendFindingsDedup(out, res.findings)
		totalLines += res.lines
		totalTrunc += res.truncated
		if res.err != nil {
			// A worker stopped early (cancellation or a read error). Its findings
			// are a prefix of the chunk's, and every earlier chunk completed, so
			// out is a prefix of the serial result. A cap-abort never reaches
			// here: the merge breaks at the cap before any aborted chunk.
			mergeErr = res.err
			break
		}
	}
	if len(out) > max {
		out = out[:max]
	}
	stats.TotalLines = totalLines
	stats.TruncatedLines = totalTrunc
	return out, stats, mergeErr
}

// appendFindingsDedup appends chunk's findings to out, collapsing a finding
// whose trimmed text equals the previous one's. Within a chunk the collapse
// already happened; this re-applies it at the seam, where chunk k's last finding
// and chunk k+1's first may be the same line. Both texts are already trimmed, so
// equality is exactly the serial trimEqual comparison.
func appendFindingsDedup(out, chunk []Finding) []Finding {
	for _, f := range chunk {
		if n := len(out); n > 0 && out[n-1].Text == f.Text {
			continue
		}
		out = append(out, f)
	}
	return out
}

// tailChunk is the unit of backward reading in TailLines.
const tailChunk = 64 << 10

// TailLines returns the last n lines of r. Reads go backward from the end in
// bounded chunks, so cost is proportional to the tail rather than to the log.
//
// Line numbers are relative to the returned window; callers that need absolute
// positions must count from the start.
//
// Every returned line is at most maxLine bytes, whichever path produced it: the
// backward path truncates each collected line, and the forward-scan fallback
// (tailByScan) bounds the scanner the same way. The fallback exists only
// because a line that spans a chunk boundary and exceeds maxLine cannot be held
// whole by the backward path, which would have to buffer it to find its start;
// scanning forward bounds it instead. The two paths therefore agree on the
// returned text, not just on the length.
func TailLines(r io.ReadSeeker, n, maxLine int) ([]Line, error) {
	return TailLinesContext(context.Background(), r, n, maxLine)
}

// TailLinesContext is TailLines with cancellation, matching the rest of the
// package: a tail over a slow ReadSeeker stops promptly when ctx is cancelled
// rather than running to completion. TailLines is the uncancellable wrapper.
func TailLinesContext(ctx context.Context, r io.ReadSeeker, n, maxLine int) ([]Line, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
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
		if err := ctx.Err(); err != nil {
			return nil, err
		}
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
				return tailByScan(ctx, r, n, maxLine)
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
func tailByScan(ctx context.Context, r io.Reader, n, maxLine int) ([]Line, error) {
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
		if err := ctxDone(ctx, line); err != nil {
			return nil, err
		}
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
