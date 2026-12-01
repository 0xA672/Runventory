package inspection

import (
	"bytes"
	"io"
	"math/rand"
	"regexp"
	"strings"
	"testing"
)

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
		got, err := StreamErrors(strings.NewReader(content), 0, DefaultMaxLineBytes)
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
	for iter := 0; iter < 200000; iter++ {
		line := gen()
		if needsPatterns(line) {
			continue
		}
		for _, p := range patterns {
			if p.re.Match(line) {
				t.Fatalf("gate suppressed a match: pattern %q matched %q", p.kind, line)
			}
		}
	}
}
