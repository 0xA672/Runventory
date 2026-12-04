package inspection

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand"
	"strings"
	"sync/atomic"
	"testing"
)

// TestSplitChunksParallelMatchesSequential is the contract for the parallel
// split: whatever the log looks like, and however many parts are asked for, it
// must return exactly the chunks SplitChunks returns — same offsets, same
// lengths, same line numbers. The shapes cover the cases the parallel pass has
// to hand to the sequential one (lines longer than a piece, a single huge line,
// a line spanning two targets) as well as the ordinary ones.
func TestSplitChunksParallelMatchesSequential(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(21))
	shapes := map[string][]byte{
		"regular lines":     synthIndexLog(rng, 3<<20, 200),
		"long lines":        synthIndexLog(rng, 3<<20, 300<<10),
		"lines past a step": synthIndexLog(rng, 4<<20, 1<<20),
		"no trailing newline": func() []byte {
			return bytes.TrimRight(synthIndexLog(rng, 2<<20, 200), "\n")
		}(),
		"one huge line":  bytes.Repeat([]byte("x"), 3<<20),
		"only newlines":  bytes.Repeat([]byte("\n"), 3<<20),
		"no newline":     bytes.Repeat([]byte("x"), 3<<20),
		"blank lines":    bytes.Repeat([]byte("\n\n\n"), 1<<20),
		"one short line": []byte("only line\n"),
		"one byte":       []byte("\n"),
	}
	for name, data := range shapes {
		size := int64(len(data))
		for _, parts := range []int{-1, 0, 1, 2, 3, 4, 5, 8, 16, 33} {
			want, err := SplitChunks(ctx, bytes.NewReader(data), size, parts)
			if err != nil {
				t.Fatalf("%s parts=%d: sequential: %v", name, parts, err)
			}
			got, err := SplitChunksParallel(ctx, bytes.NewReader(data), size, parts)
			if err != nil {
				t.Fatalf("%s parts=%d: parallel: %v", name, parts, err)
			}
			if len(got) != len(want) {
				t.Fatalf("%s parts=%d: %d chunks, want %d", name, parts, len(got), len(want))
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("%s parts=%d: chunk %d = %+v, want %+v", name, parts, i, got[i], want[i])
				}
			}
		}
	}
}

// countingReaderAt records how many ReadAt calls overlap, which is the only
// way to tell that the split really counted pieces side by side rather than one
// after another.
type countingReaderAt struct {
	r        *bytes.Reader
	inFlight atomic.Int64
	peak     atomic.Int64
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	now := c.inFlight.Add(1)
	for {
		peak := c.peak.Load()
		if now <= peak || c.peak.CompareAndSwap(peak, now) {
			break
		}
	}
	n, err := c.r.ReadAt(p, off)
	c.inFlight.Add(-1)
	return n, err
}

func TestSplitChunksParallelCountsPiecesConcurrently(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(3))
	data := synthIndexLog(rng, 8<<20, 200)
	size := int64(len(data))
	want, err := SplitChunks(ctx, bytes.NewReader(data), size, 8)
	if err != nil {
		t.Fatal(err)
	}
	// A serial reader is the control: its peak overlap must be exactly one.
	serial := &countingReaderAt{r: bytes.NewReader(data)}
	if _, err := SplitChunks(ctx, serial, size, 8); err != nil {
		t.Fatal(err)
	}
	if peak := serial.peak.Load(); peak != 1 {
		t.Fatalf("sequential split overlapped %d reads, want 1", peak)
	}

	reader := &countingReaderAt{r: bytes.NewReader(data)}
	got, err := SplitChunksParallel(ctx, reader, size, 8)
	if err != nil {
		t.Fatal(err)
	}
	if peak := reader.peak.Load(); peak < 2 {
		t.Fatalf("parallel split never had two reads in flight (peak %d)", peak)
	}
	if len(got) != len(want) {
		t.Fatalf("%d chunks, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("chunk %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// cancelOnRead cancels the context the first time the log is read, so the
// split is cancelled in the middle of its work rather than before it.
type cancelOnRead struct {
	r      *bytes.Reader
	cancel context.CancelFunc
	once   atomic.Bool
}

func (c *cancelOnRead) ReadAt(p []byte, off int64) (int, error) {
	if c.once.CompareAndSwap(false, true) {
		c.cancel()
	}
	return c.r.ReadAt(p, off)
}

func TestSplitChunksParallelStopsOnCancellation(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	data := synthIndexLog(rng, 8<<20, 200)
	size := int64(len(data))

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := SplitChunksParallel(cancelled, bytes.NewReader(data), size, 8); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled before the split: err = %v, want context.Canceled", err)
	}

	mid, cancelMid := context.WithCancel(context.Background())
	reader := &cancelOnRead{r: bytes.NewReader(data), cancel: cancelMid}
	if _, err := SplitChunksParallel(mid, reader, size, 8); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled during the split: err = %v, want context.Canceled", err)
	}
}

// failPast fails every read that touches the byte at off or starts past it,
// the way a bad sector surfaces: whichever read happens to cover it.
type failPast struct {
	r   *bytes.Reader
	off int64
	err error
}

func (f *failPast) ReadAt(p []byte, off int64) (int, error) {
	if off >= f.off || off+int64(len(p)) > f.off {
		return 0, f.err
	}
	return f.r.ReadAt(p, off)
}

func TestSplitChunksParallelReportsReadErrors(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(6))
	data := synthIndexLog(rng, 4<<20, 200)
	size := int64(len(data))
	boom := errors.New("disk went away")
	// Fail late enough that the piece probes and the first blocks succeed, and
	// once on the very last byte, which only a read that runs to the end sees.
	for _, off := range []int64{size / 2, size - 1} {
		reader := &failPast{r: bytes.NewReader(data), off: off, err: boom}
		if _, err := SplitChunksParallel(ctx, reader, size, 4); !errors.Is(err, boom) {
			t.Fatalf("read failure at %d: err = %v, want %v", off, err, boom)
		}
	}
	// A reader that makes no progress is an error, not a hang.
	if _, err := SplitChunksParallel(ctx, stuckReaderAt{}, size, 4); err == nil {
		t.Fatal("a reader that never returns data produced chunks")
	}
}

type stuckReaderAt struct{}

func (stuckReaderAt) ReadAt([]byte, int64) (int, error) { return 0, nil }

// A log whose lines are all longer than the probe limit must reach the
// sequential pass, and the indexed split must come out the same either way.
func TestSplitChunksParallelFallsBackForVeryLongLines(t *testing.T) {
	ctx := context.Background()
	line := strings.Repeat("z", splitProbeLimit+4096) + "\n"
	data := []byte(strings.Repeat(line, 6))
	size := int64(len(data))
	want, err := SplitChunks(ctx, bytes.NewReader(data), size, 4)
	if err != nil {
		t.Fatal(err)
	}
	got, err := SplitChunksParallel(ctx, bytes.NewReader(data), size, 4)
	if err != nil {
		t.Fatal(err)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("chunk %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if _, err := SplitChunksIndexed(ctx, bytes.NewReader(data), size, 4, nil); err != nil {
		t.Fatal(err)
	}
}

// The indexed split's fallback is the parallel pass, so a log with no index
// must still come out exactly as the sequential split would have it.
func TestSplitChunksIndexedWithoutIndexMatchesSequential(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(11))
	data := synthIndexLog(rng, 4<<20, 200)
	size := int64(len(data))
	for _, parts := range []int{2, 4, 8} {
		want, err := SplitChunks(ctx, bytes.NewReader(data), size, parts)
		if err != nil {
			t.Fatal(err)
		}
		got, err := SplitChunksIndexed(ctx, bytes.NewReader(data), size, parts, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("parts=%d: %d chunks, want %d", parts, len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("parts=%d: chunk %d = %+v, want %+v", parts, i, got[i], want[i])
			}
		}
	}
}

func BenchmarkSplitChunksSequential(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	data := synthIndexLog(rng, 64<<20, 200)
	ctx := context.Background()
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := SplitChunks(ctx, bytes.NewReader(data), int64(len(data)), 8); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSplitChunksParallel(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	data := synthIndexLog(rng, 64<<20, 200)
	ctx := context.Background()
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := SplitChunksParallel(ctx, bytes.NewReader(data), int64(len(data)), 8); err != nil {
			b.Fatal(err)
		}
	}
}

var _ io.ReaderAt = (*countingReaderAt)(nil)
