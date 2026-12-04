package inspection

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// buildIndex feeds data to a builder in the given chunk sizes, which is what a
// real download does with whatever the network hands it.
func buildIndex(data []byte, step int64, chunks []int) []LineIndexEntry {
	b := NewLineIndexBuilder(step)
	if len(chunks) == 0 {
		chunks = []int{1 << 20}
	}
	for len(data) > 0 {
		n := chunks[0]
		if n > len(data) {
			n = len(data)
		}
		b.Add(data[:n])
		data = data[n:]
		chunks = chunks[1:]
		if len(chunks) == 0 {
			chunks = []int{1 << 20}
		}
	}
	return b.Entries()
}

// bruteIndex is the definition: for each step mark, the first line start at or
// after it and the 1-based number of that line.
func bruteIndex(data []byte, step int64) []LineIndexEntry {
	var out []LineIndexEntry
	for mark := step; mark < int64(len(data)); mark += step {
		off := bytes.IndexByte(data[mark:], '\n')
		if off < 0 {
			break
		}
		start := mark + int64(off) + 1
		// The builder's contract: one entry per distinct boundary, and none at
		// the end of the stream.
		if start >= int64(len(data)) {
			break
		}
		if n := len(out); n > 0 && start <= out[n-1].Offset {
			continue
		}
		out = append(out, LineIndexEntry{Offset: start, Line: int64(bytes.Count(data[:start], []byte{'\n'})) + 1})
	}
	return out
}

// synthIndexLog builds a log with empty lines, ordinary lines and lines up to
// maxLine bytes, which is what makes an index non-trivial: a line longer than
// the index step pushes several marks onto one boundary.
func synthIndexLog(rng *rand.Rand, size, maxLine int) []byte {
	var b bytes.Buffer
	for b.Len() < size {
		switch rng.Intn(6) {
		case 0:
			b.WriteString("\n")
		case 1:
			b.WriteString(strings.Repeat("x", 1+rng.Intn(min(3000, maxLine))) + "\n")
		case 2:
			if maxLine > 3000 {
				b.WriteString(strings.Repeat("y", maxLine/3+rng.Intn(maxLine-maxLine/3)) + "\n")
			} else {
				fmt.Fprintf(&b, "line %d of the log\n", b.Len())
			}
		default:
			fmt.Fprintf(&b, "line %d of the log\n", b.Len())
		}
	}
	return b.Bytes()
}

func TestLineIndexBuilderMatchesBruteForce(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	for _, step := range []int64{16, 64, 1024, LineIndexStep} {
		for iter := 0; iter < 40; iter++ {
			// Lines up to three steps long, so marks can share a boundary.
			data := synthIndexLog(rng, 1+rng.Intn(int(step)*6), int(step)*3)
			want := bruteIndex(data, step)
			for _, chunking := range [][]int{
				{1 << 20},                    // one big write
				{1, 2, 3, 5, 8, 13, 21, 34},  // tiny irregular writes
				{7, 1000, 3, 65536, 1, 4096}, // mixed
			} {
				got := buildIndex(data, step, append([]int(nil), chunking...))
				if len(got) != len(want) {
					t.Fatalf("step %d: %d entries, want %d", step, len(got), len(want))
				}
				for i := range got {
					if got[i] != want[i] {
						t.Fatalf("step %d chunking %v: entry %d = %+v, want %+v", step, chunking, i, got[i], want[i])
					}
				}
			}
		}
	}
	// A log with no trailing newline, and an empty log, must not invent entries.
	if got := buildIndex([]byte("abc"), 1, nil); len(got) != 0 {
		t.Fatalf("unterminated line produced entries: %+v", got)
	}
	if got := buildIndex(nil, 16, nil); len(got) != 0 {
		t.Fatalf("empty log produced entries: %+v", got)
	}
}

// The indexed split must produce chunks that tile the file, start on line
// boundaries and carry the same line numbers a full count would give. For a
// log whose lines are all shorter than the index step it must also choose
// exactly the boundaries the sequential split chooses; with longer lines the
// two legitimately differ (the sequential pass may cut just after a very long
// line), so only the structural properties are asserted there.
func TestSplitChunksIndexedIsCorrect(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	ctx := context.Background()
	for iter := 0; iter < 40; iter++ {
		size := 1 + rng.Intn(3<<20)
		for _, tc := range []struct {
			name     string
			data     []byte
			maxLine  int
			exactPar bool
		}{
			{"short lines", synthIndexLog(rng, size, 3000), 3000, true},
			{"long lines", synthIndexLog(rng, size, int(LineIndexStep)*3), int(LineIndexStep) * 3, false},
		} {
			data := tc.data
			size := int64(len(data))
			index := buildIndex(data, LineIndexStep, nil)
			for _, parts := range []int{1, 2, 3, 8, 64} {
				chunks, err := SplitChunksIndexed(ctx, bytes.NewReader(data), size, parts, index)
				if err != nil {
					t.Fatal(err)
				}
				want, err := SplitChunks(ctx, bytes.NewReader(data), size, parts)
				if err != nil {
					t.Fatal(err)
				}
				if tc.exactPar && len(chunks) != len(want) {
					t.Fatalf("%s parts %d: %d chunks, sequential split gave %d", tc.name, parts, len(chunks), len(want))
				}
				var pos int64
				for i, c := range chunks {
					if c.Offset != pos {
						t.Fatalf("parts %d chunk %d: offset %d, want %d (chunks must tile the file)", parts, i, c.Offset, pos)
					}
					if c.Offset > 0 && data[c.Offset-1] != '\n' {
						t.Fatalf("parts %d chunk %d starts at %d, which is not a line boundary", parts, i, c.Offset)
					}
					// SplitChunks may append a trailing empty chunk at EOF; both
					// splits agree on it, and scanning it yields nothing.
					if c.Length <= 0 && !(i == len(chunks)-1 && c.Offset == size) {
						t.Fatalf("parts %d chunk %d has length %d", parts, i, c.Length)
					}
					wantLine := bytes.Count(data[:c.Offset], []byte{'\n'}) + 1
					if c.FirstLine != wantLine {
						t.Fatalf("parts %d chunk %d: FirstLine %d, want %d", parts, i, c.FirstLine, wantLine)
					}
					if tc.exactPar && c != want[i] {
						t.Fatalf("%s parts %d chunk %d = %+v, sequential split gave %+v", tc.name, parts, i, c, want[i])
					}
					pos += c.Length
				}
				if pos != size {
					t.Fatalf("%s parts %d: chunks cover %d of %d bytes", tc.name, parts, pos, size)
				}
			}
		}
	}
}

// A wrong or damaged index must never produce wrong line numbers: the split
// falls back to the sequential pass.
func TestSplitChunksIndexedFallsBackOnBadIndex(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(9))
	data := synthIndexLog(rng, 2<<20, int(LineIndexStep)*3)
	size := int64(len(data))
	good := buildIndex(data, LineIndexStep, nil)
	if len(good) < 3 {
		t.Fatalf("test log too small for an index: %d entries", len(good))
	}
	want, err := SplitChunks(ctx, bytes.NewReader(data), size, 4)
	if err != nil {
		t.Fatal(err)
	}
	mutate := func(f func([]LineIndexEntry)) []LineIndexEntry {
		cp := append([]LineIndexEntry(nil), good...)
		f(cp)
		return cp
	}
	bad := map[string][]LineIndexEntry{
		"nil":                nil,
		"empty":              {},
		"offset not a line":  mutate(func(e []LineIndexEntry) { e[1].Offset += 1 }),
		"offset past end":    mutate(func(e []LineIndexEntry) { e[1].Offset = size + 10 }),
		"offsets decreasing": mutate(func(e []LineIndexEntry) { e[2].Offset = e[0].Offset }),
		"lines decreasing":   mutate(func(e []LineIndexEntry) { e[2].Line = e[0].Line }),
		"line zero":          mutate(func(e []LineIndexEntry) { e[0].Line = 0 }),
	}
	for name, index := range bad {
		got, err := SplitChunksIndexed(ctx, bytes.NewReader(data), size, 4, index)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(got) != len(want) {
			t.Fatalf("%s: %d chunks, want %d", name, len(got), len(want))
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("%s: chunk %d = %+v, want %+v", name, i, got[i], want[i])
			}
		}
	}
	// An index that is well formed but describes a different file is caught by
	// the byte before the entry: shift every offset by one.
	shifted := mutate(func(e []LineIndexEntry) {
		for i := range e {
			e[i].Offset++
			e[i].Line++
		}
	})
	got, err := SplitChunksIndexed(ctx, bytes.NewReader(data), size, 4, shifted)
	if err != nil {
		t.Fatal(err)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("shifted index: chunk %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	// Cancellation is honoured before any read.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := SplitChunksIndexed(cancelled, bytes.NewReader(data), size, 4, good); err == nil {
		t.Fatal("cancelled split returned no error")
	}
}

// The whole point: the indexed split must not read the file. A reader that
// fails every read past a small budget proves the split stays near the
// boundaries.
type budgetReaderAt struct {
	r      *bytes.Reader
	budget int64
	reads  int64
}

func (b *budgetReaderAt) ReadAt(p []byte, off int64) (int, error) {
	b.reads += int64(len(p))
	if b.reads > b.budget {
		return 0, fmt.Errorf("read budget exceeded: %d bytes", b.reads)
	}
	return b.r.ReadAt(p, off)
}

// A1: a real read error during the indexed split must be surfaced, never
// silently reported as "no boundary" (which would return fewer chunks with no
// error). This mirrors failPast from the parallel-split tests against a valid
// index, so the indexed path — not a fallback — is what hits the failure.
func TestSplitChunksIndexedReportsReadErrors(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(6))
	data := synthIndexLog(rng, 4<<20, 200)
	size := int64(len(data))
	index := buildIndex(data, LineIndexStep, nil)
	if len(index) < 3 {
		t.Fatalf("test log too small for an index: %d entries", len(index))
	}
	boom := errors.New("disk went away")
	// The indexed split reads little, so inject where it actually reads: inside
	// the first-entry verification range, and across a chunk target's boundary
	// scan. (Unlike the parallel split it never reads the whole file, so a
	// failure on a byte it does not touch is legitimately never observed.)
	for _, off := range []int64{1000, size / 2} {
		reader := &failPast{r: bytes.NewReader(data), off: off, err: boom}
		if _, err := SplitChunksIndexed(ctx, reader, size, 4, index); !errors.Is(err, boom) {
			t.Fatalf("read failure at %d: err = %v, want %v", off, err, boom)
		}
	}
	// A reader that makes no progress is an error, not a hang or a silent
	// "no boundary".
	if _, err := SplitChunksIndexed(ctx, stuckReaderAt{}, size, 4, index); err == nil {
		t.Fatal("a reader that never returns data produced chunks")
	}
	// A clean end of input (a final unterminated line) is not an error: the
	// split simply stops placing boundaries there.
	unterminated := bytes.TrimRight(data, "\n")
	uindex := buildIndex(unterminated, LineIndexStep, nil)
	if _, err := SplitChunksIndexed(ctx, bytes.NewReader(unterminated), int64(len(unterminated)), 4, uindex); err != nil {
		t.Fatalf("unterminated final line: err = %v, want nil", err)
	}
}

// A2: a well-formed index whose Line values are shifted by a constant describes
// the right offsets but the wrong line numbers. It must fall back to the
// sequential-equivalent split rather than silently emit wrong FirstLine values.
// The first-entry count catches a uniform shift even on a short-line log where
// no boundary scan crosses a later entry.
func TestSplitChunksIndexedRejectsShiftedLineNumbers(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(9))
	data := synthIndexLog(rng, 2<<20, 200)
	size := int64(len(data))
	good := buildIndex(data, LineIndexStep, nil)
	if len(good) < 3 {
		t.Fatalf("test log too small for an index: %d entries", len(good))
	}
	want, err := SplitChunks(ctx, bytes.NewReader(data), size, 4)
	if err != nil {
		t.Fatal(err)
	}
	assertSequential := func(name string, index []LineIndexEntry) {
		t.Helper()
		got, err := SplitChunksIndexed(ctx, bytes.NewReader(data), size, 4, index)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(got) != len(want) {
			t.Fatalf("%s: %d chunks, want %d", name, len(got), len(want))
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("%s: chunk %d = %+v, want %+v (wrong line numbers must fall back)", name, i, got[i], want[i])
			}
		}
	}
	shift := func(d int64) []LineIndexEntry {
		cp := append([]LineIndexEntry(nil), good...)
		for i := range cp {
			cp[i].Line += d
		}
		return cp
	}
	assertSequential("uniform +7", shift(7))
	assertSequential("uniform -1", shift(-1))
	// A single corrupted entry: the first entry's count catches entry 0, and a
	// corrupted line on any entry breaks strict monotonicity or the count.
	first := append([]LineIndexEntry(nil), good...)
	first[0].Line += 3
	assertSequential("first entry +3", first)
}

func TestSplitChunksIndexedReadsLittle(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	data := synthIndexLog(rng, 32<<20, int(LineIndexStep)*3)
	index := buildIndex(data, LineIndexStep, nil)
	const parts = 8
	// Each boundary costs the distance from the nearest index entry plus the
	// length of the line crossing the target; the synthetic log's longest line
	// is three steps, so five steps per boundary is a generous bound.
	r := &budgetReaderAt{r: bytes.NewReader(data), budget: int64(parts) * 5 * LineIndexStep}
	chunks, err := SplitChunksIndexed(context.Background(), r, int64(len(data)), parts, index)
	if err != nil {
		t.Fatalf("indexed split read too much or failed: %v", err)
	}
	if len(chunks) != parts {
		t.Fatalf("%d chunks, want %d", len(chunks), parts)
	}
	if r.reads > r.budget || r.reads > int64(len(data))/3 {
		t.Fatalf("read %d bytes for a %d byte log", r.reads, len(data))
	}
}
