package inspection

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
	"testing"
)

// synthLog builds a deterministic, realistic CI log of at least size bytes.
// Roughly one line in 500 is a genuine error, so findings extraction runs to
// the end of the input instead of stopping at the finding cap.
func synthLog(size int) []byte {
	var b bytes.Buffer
	b.Grow(size + 256)
	i := 0
	for b.Len() < size {
		switch i % 6 {
		case 0:
			fmt.Fprintf(&b, "##[group]Run step %d\n", i)
		case 1:
			fmt.Fprintf(&b, "ok  \tpackage/%d\t0.0%ds\tcoverage: 81.2%% of statements\n", i, i%9)
		case 2:
			fmt.Fprintf(&b, "added %d packages, and audited %d packages in 3.21s\n", i, i+66)
		case 3:
			fmt.Fprintf(&b, "Downloading artifact build-output-%d (12.3 MB)\n", i)
		case 4:
			if i%3000 == 4 {
				fmt.Fprintf(&b, "--- FAIL: TestSomething%04d (0.01s)\n", i)
			} else {
				fmt.Fprintf(&b, "  %.60d ordinary output line with a reasonable width\n", i)
			}
		default:
			b.WriteString("##[endgroup]\n")
		}
		i++
	}
	return b.Bytes()
}

func benchScanner(b *testing.B, size int) {
	data := synthLog(size)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sc := newLineScanner(bytes.NewReader(data), DefaultMaxLineBytes)
		lines := 0
		for {
			_, _, err := sc.next()
			if err == io.EOF {
				break
			}
			if err != nil {
				b.Fatal(err)
			}
			lines++
		}
		if lines == 0 {
			b.Fatal("no lines")
		}
	}
}

func BenchmarkLineScanner1MiB(b *testing.B)  { benchScanner(b, 1<<20) }
func BenchmarkLineScanner16MiB(b *testing.B) { benchScanner(b, 16<<20) }

func benchStreamErrors(b *testing.B, size int) {
	data := synthLog(size)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err := StreamErrors(bytes.NewReader(data), 0, DefaultMaxLineBytes)
		if err != nil {
			b.Fatal(err)
		}
		if len(out) == 0 {
			b.Fatal("no findings")
		}
	}
}

func BenchmarkStreamErrors16MiB(b *testing.B) { benchStreamErrors(b, 16<<20) }

func BenchmarkStreamFilterGrep16MiB(b *testing.B) {
	data := synthLog(16 << 20)
	opt := FilterOptions{Pattern: regexp.MustCompile(`FAIL`), Context: 2}
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := StreamFilter(bytes.NewReader(data), opt, DefaultMaxLineBytes)
		if err != nil {
			b.Fatal(err)
		}
		if res.MatchCount == 0 {
			b.Fatal("no matches")
		}
	}
}

func BenchmarkStreamFilterNoPattern16MiB(b *testing.B) {
	data := synthLog(16 << 20)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := StreamFilter(bytes.NewReader(data), FilterOptions{}, DefaultMaxLineBytes)
		if err != nil {
			b.Fatal(err)
		}
		if res.TotalLines == 0 {
			b.Fatal("no lines")
		}
	}
}

// Rare patterns are the C3 target: almost every byte belongs to a line that can
// never match, so the benchmark isolates what block-level gating could skip.
func BenchmarkStreamFilterRareLiteral16MiB(b *testing.B) {
	data := synthLog(16 << 20)
	opt := FilterOptions{Literal: []byte("needle-not-in-this-log")}
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := StreamFilter(bytes.NewReader(data), opt, DefaultMaxLineBytes)
		if err != nil {
			b.Fatal(err)
		}
		if res.MatchCount != 0 || res.TotalLines == 0 {
			b.Fatalf("matches = %d, total = %d", res.MatchCount, res.TotalLines)
		}
	}
}

func BenchmarkStreamFilterRareRegex16MiB(b *testing.B) {
	data := synthLog(16 << 20)
	opt := FilterOptions{Pattern: regexp.MustCompile(`needle-not-in-this-log`)}
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := StreamFilter(bytes.NewReader(data), opt, DefaultMaxLineBytes)
		if err != nil {
			b.Fatal(err)
		}
		if res.MatchCount != 0 || res.TotalLines == 0 {
			b.Fatalf("matches = %d, total = %d", res.MatchCount, res.TotalLines)
		}
	}
}

func BenchmarkTailLines16MiB(b *testing.B) {
	data := synthLog(16 << 20)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		lines, err := TailLines(bytes.NewReader(data), 20, DefaultMaxLineBytes)
		if err != nil {
			b.Fatal(err)
		}
		if len(lines) != 20 {
			b.Fatalf("tail = %d", len(lines))
		}
	}
}

func BenchmarkLineScannerBytes16MiB(b *testing.B) {
	data := synthLog(16 << 20)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sc := newLineScanner(bytes.NewReader(data), DefaultMaxLineBytes)
		lines := 0
		for {
			_, _, err := sc.nextBytes()
			if err == io.EOF {
				break
			}
			if err != nil {
				b.Fatal(err)
			}
			lines++
		}
		if lines == 0 {
			b.Fatal("no lines")
		}
	}
}

func BenchmarkNeedsPatterns16MiB(b *testing.B) {
	data := synthLog(16 << 20)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sc := newLineScanner(bytes.NewReader(data), DefaultMaxLineBytes)
		hits := 0
		for {
			text, _, err := sc.nextBytes()
			if err == io.EOF {
				break
			}
			if err != nil {
				b.Fatal(err)
			}
			if needsPatterns(text) {
				hits++
			}
		}
		if hits == 0 {
			b.Fatal("no gate hits")
		}
	}
}
