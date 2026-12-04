package inspection

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

// serialErrors is the oracle the parallel path must reproduce exactly.
func serialErrors(t testing.TB, content []byte, max, maxLine int) ([]Finding, ErrorsStats) {
	t.Helper()
	out, stats, err := StreamErrorsWithStats(context.Background(), bytes.NewReader(content), max, maxLine)
	if err != nil {
		t.Fatalf("serial: %v", err)
	}
	return out, stats
}

// C/E3: the parallel extraction must reproduce the serial findings exactly —
// same kinds, same global line numbers, same duplicate collapse across seams,
// same cap — for every shape, part count and cap. The index and no-index paths
// are both exercised, since the split differs but the merge must not.
func TestStreamErrorsParallelMatchesSerial(t *testing.T) {
	// Lower the fan-out threshold so modest logs still exercise the parallel
	// path; the production threshold is a size optimization, not a correctness
	// boundary, and the merge must agree with serial at any size.
	defer func(old int64) { parallelErrorsMinBytes = old }(parallelErrorsMinBytes)
	parallelErrorsMinBytes = 1 << 16
	rng := rand.New(rand.NewSource(17))
	ctx := context.Background()
	const target = 768 << 10

	errorLine := func(i int) string { return fmt.Sprintf("error: failure number %d", i) }
	var shapes [][]byte
	// Sparse errors (the common case the flagship exists for).
	var sparse strings.Builder
	for i := 0; sparse.Len() < target; i++ {
		if i%400 == 0 {
			sparse.WriteString(errorLine(i) + "\n")
		} else {
			fmt.Fprintf(&sparse, "step %d ok\n", i)
		}
	}
	shapes = append(shapes, []byte(sparse.String()))
	// Runs of identical error lines: every seam falls inside a duplicate run.
	var runs strings.Builder
	for run := 0; runs.Len() < target; run++ {
		line := errorLine(run % 7)
		for k := 0; k < 300; k++ {
			runs.WriteString(line + "\n")
		}
	}
	shapes = append(shapes, []byte(runs.String()))
	// Dense, all-distinct errors: the cap is hit early.
	var dense strings.Builder
	for i := 0; dense.Len() < target; i++ {
		dense.WriteString(errorLine(i) + "\n")
	}
	shapes = append(shapes, []byte(dense.String()))
	// Mixed kinds and unicode-whitespace-terminated duplicates.
	var mixed strings.Builder
	kinds := []string{"error: boom", "--- FAIL: TestX", "panic: runtime error", "npm ERR! code E", "##[error]exit 1"}
	for i := 0; mixed.Len() < target; i++ {
		if i%3 == 0 {
			mixed.WriteString(kinds[i%len(kinds)] + "\u00a0\n")
			mixed.WriteString(kinds[i%len(kinds)] + "\u00a0\n") // consecutive duplicate
		} else {
			fmt.Fprintf(&mixed, "building module %d\n", i)
		}
	}
	shapes = append(shapes, []byte(mixed.String()))
	// No trailing newline.
	shapes = append(shapes, bytes.TrimRight([]byte(sparse.String()), "\n"))
	// Long lines past the index step, so marks share boundaries.
	var long strings.Builder
	for i := 0; long.Len() < target; i++ {
		if i%20 == 0 {
			long.WriteString(errorLine(i) + "\n")
		} else {
			long.WriteString(strings.Repeat("x", 1+rng.Intn(int(LineIndexStep)*2)) + "\n")
		}
	}
	shapes = append(shapes, []byte(long.String()))

	for si, content := range shapes {
		size := int64(len(content))
		index := buildIndex(content, LineIndexStep, nil)
		for _, parts := range []int{1, 2, 4, 8} {
			for _, max := range []int{0, 1, 2, 50} {
				want, wantStats := serialErrors(t, content, max, DefaultMaxLineBytes)
				for _, idx := range [][]LineIndexEntry{index, nil} {
					got, gotStats, err := StreamErrorsParallel(ctx, bytes.NewReader(content), size, parts, max, DefaultMaxLineBytes, idx)
					if err != nil {
						t.Fatalf("shape %d parts %d max %d: %v", si, parts, max, err)
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("shape %d parts %d max %d: parallel findings differ from serial\nparallel=%d serial=%d", si, parts, max, len(got), len(want))
					}
					if gotStats.TruncatedLines != wantStats.TruncatedLines {
						t.Fatalf("shape %d parts %d max %d: truncated = %d, want %d", si, parts, max, gotStats.TruncatedLines, wantStats.TruncatedLines)
					}
				}
			}
		}
	}
}

// A duplicate pair placed exactly on a chunk boundary must collapse to one
// finding, just as the serial scan collapses it. The split is computed first so
// the straddling pair is positioned deterministically at the seam.
func TestStreamErrorsParallelSeamDedupe(t *testing.T) {
	defer func(old int64) { parallelErrorsMinBytes = old }(parallelErrorsMinBytes)
	parallelErrorsMinBytes = 1 << 16
	ctx := context.Background()
	// Build a log whose every line is the same error, so whatever boundary the
	// split chooses, the lines on both sides are identical.
	line := "error: identical across the seam"
	var b strings.Builder
	for b.Len() < 768<<10 {
		b.WriteString(line + "\n")
	}
	content := []byte(b.String())
	size := int64(len(content))
	chunks, err := SplitChunksIndexed(ctx, bytes.NewReader(content), size, 4, buildIndex(content, LineIndexStep, nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) < 2 {
		t.Fatalf("expected several chunks, got %d", len(chunks))
	}
	// Confirm a seam really falls between two identical lines.
	for _, c := range chunks[1:] {
		if c.Offset == 0 || content[c.Offset-1] != '\n' {
			t.Fatalf("chunk offset %d is not a line boundary", c.Offset)
		}
	}
	got, _, err := StreamErrorsParallel(ctx, bytes.NewReader(content), size, 4, 0, DefaultMaxLineBytes, buildIndex(content, LineIndexStep, nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Text != line || got[0].Line != 1 {
		t.Fatalf("seam duplicates not collapsed: %#v", got)
	}
}

// The cap reached exactly at a seam must still produce the serial prefix.
func TestStreamErrorsParallelCapAtSeam(t *testing.T) {
	defer func(old int64) { parallelErrorsMinBytes = old }(parallelErrorsMinBytes)
	parallelErrorsMinBytes = 1 << 16
	ctx := context.Background()
	var b strings.Builder
	for i := 0; b.Len() < 768<<10; i++ {
		fmt.Fprintf(&b, "error: distinct %d\n", i)
	}
	content := []byte(b.String())
	size := int64(len(content))
	for _, max := range []int{1, 2, 3, 7, 50} {
		want, _ := serialErrors(t, content, max, DefaultMaxLineBytes)
		got, _, err := StreamErrorsParallel(ctx, bytes.NewReader(content), size, 8, max, DefaultMaxLineBytes, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("max %d: cap-at-seam mismatch (%d vs %d findings)", max, len(got), len(want))
		}
	}
}

// Cancellation mid-scan returns a prefix of the serial findings plus ctx.Err().
func TestStreamErrorsParallelCancellation(t *testing.T) {
	defer func(old int64) { parallelErrorsMinBytes = old }(parallelErrorsMinBytes)
	parallelErrorsMinBytes = 1 << 16
	var b strings.Builder
	for i := 0; b.Len() < 1<<20; i++ {
		if i%100 == 0 {
			fmt.Fprintf(&b, "error: boom %d\n", i)
		} else {
			fmt.Fprintf(&b, "line %d\n", i)
		}
	}
	content := []byte(b.String())
	size := int64(len(content))

	// Already cancelled: no work, no findings.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := StreamErrorsParallel(cancelled, bytes.NewReader(content), size, 4, 0, DefaultMaxLineBytes, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancelled: err = %v, want context.Canceled", err)
	}

	// Cancel during the scan: the result is a prefix of the serial findings. A
	// valid index keeps the split's reads small so cancellation lands in the
	// chunk scans rather than the split.
	mid, cancelMid := context.WithCancel(context.Background())
	reader := &cancelAfterReaderAt{r: bytes.NewReader(content), cancel: cancelMid, after: size / 2}
	got, _, err := StreamErrorsParallel(mid, reader, size, 4, 0, DefaultMaxLineBytes, buildIndex(content, LineIndexStep, nil))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-cancel: err = %v, want context.Canceled", err)
	}
	want, _ := serialErrors(t, content, 0, DefaultMaxLineBytes)
	if len(got) > len(want) {
		t.Fatalf("partial result longer than the full result: %d > %d", len(got), len(want))
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("partial finding %d = %+v, want prefix %+v", i, got[i], want[i])
		}
	}
}

// cancelAfterReaderAt cancels once cumulative reads pass a byte threshold. The
// counter is atomic because chunk scans read concurrently.
type cancelAfterReaderAt struct {
	r      *bytes.Reader
	cancel context.CancelFunc
	after  int64
	read   atomic.Int64
}

func (c *cancelAfterReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if c.read.Add(int64(len(p))) >= c.after {
		c.cancel()
	}
	return c.r.ReadAt(p, off)
}

// A read error during a chunk scan is surfaced, with the prefix found so far.
func TestStreamErrorsParallelReadError(t *testing.T) {
	var b strings.Builder
	for i := 0; b.Len() < 6<<20; i++ {
		// Sparse enough that the cap is never reached, so no chunk is cap-aborted
		// and the failing chunk's scan actually runs into the bad window.
		if i%5000 == 0 {
			fmt.Fprintf(&b, "error: boom %d\n", i)
		} else {
			fmt.Fprintf(&b, "line %d\n", i)
		}
	}
	content := []byte(b.String())
	size := int64(len(content))
	boom := errors.New("disk went away")
	// Fail reads in a window between two chunk targets, where no split probe
	// reads (they sit near the targets and the first entry) but a chunk scan
	// does: this exercises the merge's per-chunk error path, not the split's.
	lo := size/2 + LineIndexStep
	hi := size/2 + 2*LineIndexStep
	reader := &failWindow{r: bytes.NewReader(content), lo: lo, hi: hi, err: boom}
	got, _, err := StreamErrorsParallel(context.Background(), reader, size, 4, 0, DefaultMaxLineBytes, buildIndex(content, LineIndexStep, nil))
	if !errors.Is(err, boom) {
		t.Fatalf("read error: err = %v, want %v", err, boom)
	}
	// The findings returned are a prefix of the serial result.
	want, _ := serialErrors(t, content, 0, DefaultMaxLineBytes)
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("partial finding %d = %+v, want prefix %+v", i, got[i], want[i])
		}
	}
}

// failWindow fails reads whose start falls in [lo, hi).
type failWindow struct {
	r      *bytes.Reader
	lo, hi int64
	err    error
}

func (f *failWindow) ReadAt(p []byte, off int64) (int, error) {
	if off >= f.lo && off < f.hi {
		return 0, f.err
	}
	return f.r.ReadAt(p, off)
}

// E4: the tail is cancellable like the rest of the package, and the ctx form
// agrees with the uncancellable wrapper on a normal scan.
func TestTailLinesContextCancellation(t *testing.T) {
	content := []byte("a\nb\nc\nd\ne\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := TailLinesContext(ctx, bytes.NewReader(content), 2, DefaultMaxLineBytes); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	want, err := TailLines(bytes.NewReader(content), 2, DefaultMaxLineBytes)
	if err != nil {
		t.Fatal(err)
	}
	got, err := TailLinesContext(context.Background(), bytes.NewReader(content), 2, DefaultMaxLineBytes)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ctx form differs from wrapper: %#v vs %#v", got, want)
	}
}

// E5: at exactly maxLine bytes a line is not truncated, so a match at its end is
// found; one byte shorter and the same line is truncated and the match is lost.
// This pins the gate+prefix interaction at the inclusive limit, the extraction
// analogue of TestLineScannerLimitIsInclusive.
func TestStreamErrorsAtLineLimit(t *testing.T) {
	ctx := context.Background()
	// "timeout" matches the timeout pattern at end-of-line; the gate needle
	// "time" is present. The line is exactly 7 bytes.
	content := []byte("timeout\n")
	got, stats, err := StreamErrorsWithStats(ctx, bytes.NewReader(content), 0, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Kind != "timeout" || stats.TruncatedLines != 0 {
		t.Fatalf("exactly maxLine: findings=%#v truncated=%d, want one timeout finding and 0 truncated", got, stats.TruncatedLines)
	}
	got, stats, err = StreamErrorsWithStats(ctx, bytes.NewReader(content), 0, 6)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 || stats.TruncatedLines != 1 {
		t.Fatalf("one under maxLine: findings=%#v truncated=%d, want no finding and 1 truncated", got, stats.TruncatedLines)
	}
	// A gate needle ending at the very last byte of an exactly-maxLine line is
	// seen (not truncated): the count stays 0, and rises to 1 one byte shorter.
	needleAtEnd := []byte(strings.Repeat("a", 97) + "err") // 100 bytes, "err" at the end
	_, stats, err = StreamErrorsWithStats(ctx, bytes.NewReader(needleAtEnd), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if stats.TruncatedLines != 0 {
		t.Fatalf("needle at last byte of exactly-maxLine line: truncated=%d, want 0", stats.TruncatedLines)
	}
	_, stats, err = StreamErrorsWithStats(ctx, bytes.NewReader(needleAtEnd), 0, 99)
	if err != nil {
		t.Fatal(err)
	}
	if stats.TruncatedLines != 1 {
		t.Fatalf("needle past maxLine: truncated=%d, want 1", stats.TruncatedLines)
	}
}
