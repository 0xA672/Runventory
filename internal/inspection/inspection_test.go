package inspection

import (
	"regexp"
	"strings"
	"testing"
)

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
	fr := Filter(lines, FilterOptions{})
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
	fr := Filter(lines, FilterOptions{Pattern: regexp.MustCompile("error"), Context: 1})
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
	fr := Filter(lines, FilterOptions{Pattern: regexp.MustCompile("error"), MaxMatches: 2})
	if !fr.CapApplied || len(fr.Matches) != 2 || fr.MatchCount != 3 {
		t.Fatalf("cap: %#v", fr)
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
	got := ExtractErrors(content, 10)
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
	if got := ExtractErrors(content, 10); len(got) != 0 {
		t.Fatalf("unexpected findings: %#v", got)
	}
}

func TestExtractErrorsDedupeAndCap(t *testing.T) {
	content := []byte("error: same\nerror: same\nerror: same\nerror: other\n")
	got := ExtractErrors(content, 2)
	if len(got) != 2 {
		t.Fatalf("cap not applied: %#v", got)
	}
	got = ExtractErrors(content, 10)
	if len(got) != 2 {
		t.Fatalf("dedupe not applied: %#v", got)
	}
}
