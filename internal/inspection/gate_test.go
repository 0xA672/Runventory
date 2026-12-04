package inspection

import (
	"bytes"
	"context"
	"io"
	"math/rand"
	"regexp"
	"regexp/syntax"
	"strings"
	"testing"
	"unicode"
)

// hasNonASCIIFold reports whether r's simple-fold orbit contains a non-ASCII
// rune, which is what makes an ASCII-only gate unsound for it.
func hasNonASCIIFold(r rune) bool {
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		if f >= 0x80 {
			return true
		}
	}
	return false
}

// gateWitness produces a line that the pattern matches. The gate is only
// allowed to skip a line when no pattern would have matched it, so every
// pattern needs at least one witness that proves the gate lets it through.
func gateWitnesses() map[string][]string {
	return map[string][]string{
		"github-annotation": {"##[error]went wrong"},
		"github-command":    {"::error file=a.go,line=3::broken"},
		"go-test-failure":   {"--- FAIL: TestX (0.01s)"},
		"go-test-package":   {"FAIL\tpkg/thing\t0.2s"},
		"go-panic":          {"panic: runtime error", "fatal error: concurrent map writes"},
		"go-build":          {"main.go:12:3: undefined: x"},
		"rust-diagnostic":   {"error[E0308]: mismatched types", "error: cannot find value"},
		"compiler-error":    {"  fatal error: stdlib.h: no such file", "\tError: missing semicolon"},
		"error-line":        {"the build ended with an error: disk full"},
		"pytest-failure":    {"E   AssertionError: values differ", "E  x"},
		"assertion":         {"AssertionError: 1 != 2", "assert failed"},
		"npm-error":         {"npm ERR! code ELIFECYCLE"},
		"process-exit":      {"Process completed with exit code 2."},
		"nonzero-exit":      {"command terminated with status 137", "exited with code 127"},
		"make-error":        {"make: *** [target] Error 1", "make[2]: *** [x] Error 2"},
		"cmake-error":       {"CMake Error at CMakeLists.txt:3"},
		"dotnet-error":      {"Program.cs(12,5): error CS1002: ; expected"},
		"java-exception":    {"Exception in thread \"main\" java.lang.NullPointerException", "Caused by: java.io.IOException"},
		"segfault":          {"Segmentation fault (core dumped)"},
		"timeout":           {"timed out after 30s", "timeout: operation took too long"},
	}
}

// The gate must never suppress a line a pattern would have matched. This is the
// invariant that makes the prefilter an optimization rather than a behaviour
// change, and it is checked for every pattern rather than for a sample.
func TestGateNeverSuppressesAMatch(t *testing.T) {
	witnesses := gateWitnesses()
	if len(witnesses) != len(patterns) {
		t.Fatalf("%d witnesses for %d patterns; every pattern needs one", len(witnesses), len(patterns))
	}
	seen := map[string]bool{}
	for _, p := range patterns {
		lines, ok := witnesses[p.kind]
		if !ok {
			t.Fatalf("pattern %q has no witness; the gate may suppress it", p.kind)
		}
		seen[p.kind] = true
		for _, line := range lines {
			if !p.re.MatchString(line) {
				t.Fatalf("witness %q does not match pattern %q; fix the witness", line, p.kind)
			}
			if !needsPatterns([]byte(line)) {
				t.Fatalf("gate suppressed %q, which pattern %q matches", line, p.kind)
			}
			// Case folding must not defeat the gate either.
			upper := strings.ToUpper(line)
			if !needsPatterns([]byte(upper)) {
				t.Fatalf("gate suppressed upper-cased %q for pattern %q", upper, p.kind)
			}
		}
	}
	for kind := range seen {
		if witnesses[kind] == nil {
			t.Fatalf("unreachable")
		}
	}
}

// gateFoldVariants returns every string obtained by replacing any subset of the
// runes of line that have a non-ASCII simple-fold orbit member with any member
// of that orbit (s/S/ſ, k/K/K), so a test follows the engine's real folding
// rather than a hand-picked substitution. Other runes are kept as written.
func gateFoldVariants(line string) []string {
	out := []string{""}
	for _, r := range line {
		set := []rune{r}
		if hasNonASCIIFold(r) {
			set = set[:0]
			seen := map[rune]bool{}
			for f := r; !seen[f]; f = unicode.SimpleFold(f) {
				seen[f] = true
				set = append(set, f)
			}
		}
		var next []string
		for _, prefix := range out {
			for _, c := range set {
				next = append(next, prefix+string(c))
			}
		}
		out = next
	}
	return out
}

// Go's (?i) is Unicode case folding: ſ (U+017F) folds to s and the Kelvin
// sign (U+212A) folds to k, but the gate folds ASCII only. A needle for a
// (?i) pattern that contains s or k would be byte-absent from a line the
// pattern matches, and the gate would suppress a real finding. These variants
// prove the gate still lets such lines through.
func TestGateNeverSuppressesFoldVariants(t *testing.T) {
	for _, p := range patterns {
		for _, line := range gateWitnesses()[p.kind] {
			for _, v := range gateFoldVariants(line) {
				if !p.re.MatchString(v) {
					continue // a case-sensitive pattern rightly rejects the variant
				}
				if !needsPatterns([]byte(v)) {
					t.Fatalf("gate suppressed fold variant %q, which pattern %q matches", v, p.kind)
				}
				got, err := StreamErrors(context.Background(), strings.NewReader(v+"\n"), 10, DefaultMaxLineBytes)
				if err != nil {
					t.Fatal(err)
				}
				if len(got) != 1 {
					t.Fatalf("StreamErrors found %d findings for %q, want 1", len(got), v)
				}
			}
		}
	}
	// The two concrete cases: a leading ſ defeats a "segmentation" needle and a
	// ſ inside "process" defeats a "process" needle.
	for _, line := range []string{"ſegmentation fault", "proceſs completed with exit code 1"} {
		if !needsPatterns([]byte(line)) {
			t.Fatalf("gate suppressed %q", line)
		}
	}
}

// Property test: on randomly generated content, extraction with the gate must
// produce exactly the findings a gate-free scan produces.
func TestStreamErrorsGateIsTransparent(t *testing.T) {
	alphabet := []string{
		"error", "Error", "ERROR", "fail", "FAIL", "panic", "pani", "assert",
		"npm ERR!", "exited", "terminated", "***", "cmake", "exception",
		"caused by", "segmentation", "core dumped", "timeout", "timed out",
		"process completed with exit code 1", "::error", ".go:12:3: ",
		"##[error]", "--- FAIL: TestX", "FAIL\tpkg", "make: ***", "E   x",
		"ok", "ordinary output", " ", "\t", ":", ".", "-", "12345", "##[group]",
	}
	rng := rand.New(rand.NewSource(20261201))
	for iter := 0; iter < 400; iter++ {
		var b strings.Builder
		for line := 0; line < 40; line++ {
			parts := rng.Intn(6)
			for p := 0; p < parts; p++ {
				b.WriteString(alphabet[rng.Intn(len(alphabet))])
			}
			b.WriteByte('\n')
		}
		content := b.String()
		got, err := StreamErrors(context.Background(), strings.NewReader(content), 0, DefaultMaxLineBytes)
		if err != nil {
			t.Fatal(err)
		}
		want := naiveStreamErrors(content)
		if len(got) != len(want) {
			t.Fatalf("iter %d: gate changed the finding count: %d vs %d\ncontent:\n%s", iter, len(got), len(want), content)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("iter %d finding %d = %+v, want %+v", iter, i, got[i], want[i])
			}
		}
	}
}

// naiveStreamErrors is the uncompiled reference implementation: every pattern
// is evaluated against every line, with no prefilter.
func naiveStreamErrors(content string) []Finding {
	const max = 200
	var out []Finding
	line := 0
	sc := newLineScanner(strings.NewReader(content), DefaultMaxLineBytes)
	for {
		text, _, err := sc.next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			return out
		}
		line++
		for _, p := range patterns {
			if !p.re.MatchString(text) {
				continue
			}
			trimmed := strings.TrimSpace(text)
			if len(out) > 0 && out[len(out)-1].Text == trimmed {
				break
			}
			out = append(out, Finding{Kind: p.kind, Line: line, Text: trimmed})
			break
		}
		if len(out) >= max {
			return out
		}
	}
}

// The automaton is built from a needle list that is a superset of what the
// patterns need. This checks the needles themselves, independent of the
// witnesses above, by asking the automaton directly.
func TestGateAutomatonBasics(t *testing.T) {
	a := buildGateAutomaton(gateNeedles)
	cases := map[string]bool{
		"":                    false,
		"ordinary":            false,
		"ERROR: x":            true,
		"Panic: boom":         true,
		"main.go:1:2: x":      true,
		"a***b":               true,
		"no needle here":      false,
		"timestampout":        true, // "time" is a needle
		"caused by":           true,
		"process completed":   true,
		"segfault":            false,
		"Segmentation fault":  true,
		"  \t  ":              false,
		"PA-EXPECTED-NOTHING": false,
	}
	for line, want := range cases {
		if got := a.Match([]byte(line)); got != want {
			t.Fatalf("Match(%q) = %v, want %v", line, got, want)
		}
	}
	// Every needle must be found by the automaton itself, in any case.
	for _, n := range gateNeedles {
		for _, form := range []string{string(n), strings.ToUpper(string(n))} {
			if !a.Match([]byte("xx" + form + "yy")) {
				t.Fatalf("automaton missed its own needle %q", form)
			}
		}
	}
}

// Long lines must not defeat the gate, and matching must stay bounded.
func TestGateHandlesLongLines(t *testing.T) {
	long := bytes.Repeat([]byte("x"), 1<<20-64)
	line := append(append([]byte{}, long...), []byte(" error: at the very end")...)
	if !needsPatterns(line) {
		t.Fatal("gate missed an error at the end of a long line")
	}
	if needsPatterns(long) {
		t.Fatal("gate reported a false positive on clean filler")
	}
}

var _ = regexp.MustCompile

// The strongest form of the invariant: for arbitrary byte content, the gate
// reporting "no needle" must imply that no pattern matches. This samples the
// whole byte range, including invalid UTF-8 and control characters, so a gap
// in the needle set shows up as a concrete failing input rather than as a
// finding that silently never appears in a report.
func TestGateNeverSuppressesAnyMatch(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	// Seeds that are close to the patterns, then random mutations of them, find
	// near-miss cases far more effectively than uniform noise alone.
	seeds := []string{
		"##[error]x", "::error::y", "--- FAIL: T", "FAIL\tp", "panic: z",
		"fatal error: q", "a.go:1:2: c", "error[E1]: d", "error: e", "\tError: f",
		"E   g", "AssertionError", "npm ERR!", "process completed with exit code 3",
		"exited with code 4", "terminated with status 5", "make: *** t",
		"CMake Error at x", "f(1,2): error CS1", "Exception in thread main",
		"Caused by: io", "Segmentation fault", "core dumped", "timed out after 1",
		"timeout: x", " timeout", "ordinary line", "",
	}
	gen := func() []byte {
		switch rng.Intn(3) {
		case 0:
			b := make([]byte, rng.Intn(40))
			rng.Read(b)
			return b
		case 1:
			base := []byte(seeds[rng.Intn(len(seeds))])
			for i := 0; i < rng.Intn(4); i++ {
				if len(base) == 0 {
					break
				}
				base[rng.Intn(len(base))] = byte(rng.Intn(256))
			}
			return base
		default:
			a := seeds[rng.Intn(len(seeds))]
			b := seeds[rng.Intn(len(seeds))]
			var out []byte
			out = append(out, a...)
			if rng.Intn(2) == 0 {
				out = append(out, byte(rng.Intn(256)))
			}
			out = append(out, b...)
			return out
		}
	}
	patternMaskOnce.Do(initPatternMasks)
	for iter := 0; iter < 200000; iter++ {
		line := gen()
		hit := gateMask(line)
		for i, p := range patterns {
			if !p.re.Match(line) {
				continue
			}
			if hit == 0 {
				t.Fatalf("gate suppressed a match: pattern %q matched %q", p.kind, line)
			}
			if hit&patternMasks[i] == 0 {
				t.Fatalf("pattern %q matched %q but none of its required needles is present", p.kind, line)
			}
		}
	}
	// The same must hold for every Unicode fold variant of every witness, which
	// is where an ASCII-only needle set is most likely to be wrong.
	for _, p := range patterns {
		for _, w := range gateWitnesses()[p.kind] {
			for _, v := range gateFoldVariants(w) {
				if !p.re.MatchString(v) {
					continue
				}
				if gateMask([]byte(v))&patternMasks[indexOfKind(t, p.kind)] == 0 {
					t.Fatalf("pattern %q matched fold variant %q but its required needles are absent", p.kind, v)
				}
			}
		}
	}
}

// needleBit returns the gate mask bit of one needle.
func needleBit(t *testing.T, needle string) uint32 {
	t.Helper()
	for i, n := range gateNeedles {
		if string(n) == needle {
			return 1 << uint(i)
		}
	}
	t.Fatalf("needle %q is not in gateNeedles", needle)
	return 0
}

// The per-pattern masks are what lets a gated line run a few regexps instead of
// twenty. Each must be a necessary condition: a pattern may only be skipped
// when none of its required needles is present.
func TestPatternMasksAreNecessary(t *testing.T) {
	patternMaskOnce.Do(initPatternMasks)
	cases := map[string]uint32{
		// One needle decides it.
		"timeout":      needleBit(t, "time"),
		"make-error":   needleBit(t, "***"),
		"process-exit": needleBit(t, "completed"),
		"go-build":     needleBit(t, ".go:"),
		// Every branch of the alternation contributes.
		"nonzero-exit": needleBit(t, "exited") | needleBit(t, "terminated"),
		"segfault":     needleBit(t, "egment") | needleBit(t, "core dump"),
		"go-panic":     needleBit(t, "pani") | needleBit(t, "err"),
		"assertion":    needleBit(t, "err") | needleBit(t, "fail"),
		// An anchored shape no needle can express: unrestricted.
		"pytest-failure": allNeedles,
	}
	for _, p := range patterns {
		want, ok := cases[p.kind]
		if !ok {
			continue
		}
		if got := patternMasks[indexOfKind(t, p.kind)]; got != want {
			t.Fatalf("mask for %q = %b, want %b", p.kind, got, want)
		}
	}
	// Every pattern must have a mask, and a restricted mask may only name
	// needles the gate actually has.
	for i, p := range patterns {
		if patternMasks[i] == 0 {
			t.Fatalf("pattern %q has an empty mask, which would suppress every line", p.kind)
		}
		if patternMasks[i] == allNeedles {
			continue
		}
		if patternMasks[i]&^(1<<uint(len(gateNeedles))-1) != 0 {
			t.Fatalf("pattern %q mask names a needle outside gateNeedles", p.kind)
		}
	}
}

func indexOfKind(t *testing.T, kind string) int {
	t.Helper()
	for i, p := range patterns {
		if p.kind == kind {
			return i
		}
	}
	t.Fatalf("no pattern %q", kind)
	return -1
}

// The derivation itself: a folded literal never gets credit for a needle
// containing s or k (Go's (?i) folds ſ and the Kelvin sign, which the gate
// cannot see), and an alternation with a branch that pins nothing is
// unrestricted.
func TestRequiredNeedleMaskDerivation(t *testing.T) {
	needles := [][]byte{[]byte("err"), []byte("time"), []byte("status"), []byte("fail")}
	mask := func(src string) uint32 {
		t.Helper()
		tree, err := syntax.Parse(src, syntax.Perl)
		if err != nil {
			t.Fatalf("parse %q: %v", src, err)
		}
		return requiredNeedleMask(tree, needles)
	}
	const errBit, timeBit, statusBit, failBit = 1, 2, 4, 8
	for src, want := range map[string]uint32{
		`error: `:           errBit,
		`ERROR: `:           errBit, // case-insensitive by the gate's folding
		`(?i)error: `:       errBit, // s/k-free needle, credited
		`(?i)status `:       0,      // s in the needle: never credited to a folded literal
		`status `:           statusBit,
		`^timeout`:          timeBit,
		`fail|timeout`:      failBit | timeBit,
		`fail|.*`:           0, // an unrestricted branch makes the pattern unrestricted
		`(fail|timeout)+`:   failBit | timeBit,
		`(fail|timeout)*`:   0,
		`x{2,5}timeout`:     timeBit,
		`x{0,5}timeout`:     timeBit,
		`\d+ errors`:        errBit,
		`[ab]+timeout`:      timeBit,
		`^$`:                0,
		`(?i)timed out|err`: timeBit | errBit,
	} {
		if got := mask(src); got != want {
			t.Fatalf("requiredNeedleMask(%q) = %b, want %b", src, got, want)
		}
	}
}

// MatchIDs must agree with Match and with a plain substring search for every
// needle, over content that includes NUL and high bytes.
func TestAutomatonMatchIDsParity(t *testing.T) {
	needles := [][]byte{[]byte("err"), []byte("fail"), []byte("timeout"), []byte("错误"), []byte("\x00\xff")}
	a := buildAutomaton(needles, false)
	corpus := []string{
		"", "error: boom", "FAIL fast", "a timeout occurred", "an 错误 happened",
		"nothing here", "err", "fail", "timeout", "错误", "\x00", "\xff", "a\x00b",
		"err\x00fail", "time\xffout", "错误err", "x错误y", "errfailtimeout",
	}
	for _, line := range corpus {
		ids := a.MatchIDs([]byte(line))
		if (ids != 0) != a.Match([]byte(line)) {
			t.Fatalf("%q: MatchIDs = %b but Match = %v", line, ids, a.Match([]byte(line)))
		}
		for i, n := range needles {
			want := bytes.Contains([]byte(line), n)
			if got := ids&(1<<uint(i)) != 0; got != want {
				t.Fatalf("%q: needle %q reported %v, want %v", line, n, got, want)
			}
		}
	}
}
