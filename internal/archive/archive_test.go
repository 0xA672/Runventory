package archive

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeZip(t *testing.T, build func(*zip.Writer)) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	build(zw)
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	path := filepath.Join(t.TempDir(), "logs.zip")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func addFile(t *testing.T, zw *zip.Writer, name string, data []byte, mode fs.FileMode) {
	t.Helper()
	hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
	if mode != 0 {
		hdr.SetMode(mode)
	}
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
}

func TestSafeEntryName(t *testing.T) {
	valid := []string{"job.log", "1_job.txt", "dir/job.log", "back\\slash.log"}
	for _, name := range valid {
		if err := SafeEntryName(name); err != nil {
			t.Fatalf("SafeEntryName(%q) = %v, want nil", name, err)
		}
	}
	invalid := []string{"", "../evil.log", "/abs/evil.log", "C:/evil.log", "a/../../evil.log", "nul\x00.log",
		// Windows cannot represent these names, so an archive containing one
		// cannot be extracted there.
		"NUL", "nul.txt", "CON", "dir/COM1.log", "lpt9", "aux"}
	for _, name := range invalid {
		if err := SafeEntryName(name); err == nil {
			t.Fatalf("SafeEntryName(%q) = nil, want error", name)
		}
	}
}

// A failed underlying write is terminal: the cap writer must not hand the next
// chunk to a stream that already reported failure.
type failWriter struct{ calls int }

func (f *failWriter) Write(p []byte) (int, error) {
	f.calls++
	return 0, errors.New("disk full")
}

func TestCapWriterLatchesWriterError(t *testing.T) {
	fw := &failWriter{}
	c := &capWriter{w: fw, fileLeft: 100, totalLeft: 100, sepLeft: 10}
	if _, err := c.Write([]byte("first")); err == nil {
		t.Fatal("expected the writer error")
	}
	if _, err := c.Write([]byte("second")); err == nil {
		t.Fatal("a write after a failed write succeeded")
	}
	if fw.calls != 1 {
		t.Fatalf("underlying writer called %d times, want 1", fw.calls)
	}
}

func TestReadZipExtractsContent(t *testing.T) {
	path := writeZip(t, func(zw *zip.Writer) {
		addFile(t, zw, "1_test-linux.txt", []byte("line one\nline two\n"), 0)
	})
	files, err := ReadZip(path, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || string(files[0].Data) != "line one\nline two\n" {
		t.Fatalf("unexpected extraction: %#v", files)
	}
}

func TestReadZipRejectsTraversal(t *testing.T) {
	path := writeZip(t, func(zw *zip.Writer) {
		addFile(t, zw, "../escape.txt", []byte("x"), 0)
	})
	_, err := ReadZip(path, DefaultLimits())
	if err == nil || !strings.Contains(err.Error(), "unsafe") {
		t.Fatalf("err = %v, want unsafe entry error", err)
	}
}

func TestReadZipRejectsSymlink(t *testing.T) {
	path := writeZip(t, func(zw *zip.Writer) {
		addFile(t, zw, "link", []byte("/etc/passwd"), fs.ModeSymlink|0o777)
	})
	_, err := ReadZip(path, DefaultLimits())
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("err = %v, want symlink error", err)
	}
}

func TestReadZipRejectsOversize(t *testing.T) {
	path := writeZip(t, func(zw *zip.Writer) {
		addFile(t, zw, "big.log", bytes.Repeat([]byte("a"), 1024), 0)
	})
	_, err := ReadZip(path, Limits{MaxEntries: 4, MaxFileBytes: 512, MaxTotalBytes: 4096})
	if err == nil {
		t.Fatal("expected size limit error")
	}
}

func TestReadZipRejectsTooManyEntries(t *testing.T) {
	path := writeZip(t, func(zw *zip.Writer) {
		for _, n := range []string{"a", "b", "c"} {
			addFile(t, zw, n, []byte("x"), 0)
		}
	})
	_, err := ReadZip(path, Limits{MaxEntries: 2, MaxFileBytes: 1024, MaxTotalBytes: 4096})
	if err == nil {
		t.Fatal("expected entry count error")
	}
}

func TestReadZipNotAZip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plain.txt")
	if err := os.WriteFile(path, []byte("not a zip"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadZip(path, DefaultLimits()); err == nil {
		t.Fatal("expected error for non-zip input")
	}
}

// Entry boundaries are joined with exactly one newline when an entry does not
// already end with one. Nothing else is rewritten.
func TestExtractToJoinRule(t *testing.T) {
	path := writeZip(t, func(zw *zip.Writer) {
		addFile(t, zw, "1_a.txt", []byte("first"), 0)
		addFile(t, zw, "2_b.txt", []byte("second\n"), 0)
		addFile(t, zw, "3_c.txt", []byte("third\n"), 0)
	})
	var buf bytes.Buffer
	stats, err := ExtractTo(&buf, path, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := buf.String(), "first\nsecond\nthird\n"; got != want {
		t.Fatalf("joined = %q, want %q", got, want)
	}
	if stats.Entries != 3 {
		t.Fatalf("entries = %d", stats.Entries)
	}
	if want := int64(len("first") + len("second\n") + len("third\n")); stats.Bytes != want {
		t.Fatalf("bytes = %d, want %d", stats.Bytes, want)
	}
}

func TestExtractToRejectsTraversal(t *testing.T) {
	path := writeZip(t, func(zw *zip.Writer) {
		addFile(t, zw, "../escape.txt", []byte("x"), 0)
	})
	var buf bytes.Buffer
	if _, err := ExtractTo(&buf, path, DefaultLimits()); err == nil || !strings.Contains(err.Error(), "unsafe") {
		t.Fatalf("err = %v, want unsafe entry error", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("content was written before rejection: %q", buf.String())
	}
}

// The pre-check rejects an entry whose *declared* size is over the cap before a
// single byte is streamed. The old test named this "enforced during streaming";
// naming it after what it actually covers keeps the gap visible, and the forged
// tests below cover the streaming path.
func TestExtractToRejectsOversizeDeclaredEntry(t *testing.T) {
	path := writeZip(t, func(zw *zip.Writer) {
		addFile(t, zw, "big.txt", bytes.Repeat([]byte("a"), 4096), 0)
	})
	var buf bytes.Buffer
	_, err := ExtractTo(&buf, path, Limits{MaxEntries: 4, MaxFileBytes: 512, MaxTotalBytes: 2048})
	if err == nil {
		t.Fatal("expected a size error")
	}
	if !strings.Contains(err.Error(), "exceeds 512 bytes") {
		t.Fatalf("err = %v, want the per-file cap message", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("content was written before rejection: %q", buf.String())
	}
}

// An empty entry contributes no content, so it must not contribute a boundary
// either: the only newline ever emitted separates two entries that both have
// bytes.
func TestExtractToEmptyEntryJoinRule(t *testing.T) {
	cases := []struct {
		name    string
		entries [][]byte
		want    string
	}{
		{"leading empty", [][]byte{nil, []byte("data\n")}, "data\n"},
		{"two leading empties", [][]byte{nil, nil, []byte("z")}, "z"},
		{"middle empty", [][]byte{[]byte("a"), nil, []byte("b")}, "a\nb"},
		{"trailing empty", [][]byte{[]byte("x"), nil}, "x\n"},
		{"only empty", [][]byte{nil}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeZip(t, func(zw *zip.Writer) {
				for i, data := range tc.entries {
					addFile(t, zw, fmt.Sprintf("%d_job.txt", i+1), data, 0)
				}
			})
			var buf bytes.Buffer
			stats, err := ExtractTo(&buf, path, DefaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			if got := buf.String(); got != tc.want {
				t.Fatalf("joined = %q, want %q", got, tc.want)
			}
			if stats.Entries != len(tc.entries) {
				t.Fatalf("entries = %d, want %d", stats.Entries, len(tc.entries))
			}
		})
	}
}

// rawZipEntry describes one hand-assembled entry whose declared uncompressed
// size may disagree with the stored payload. archive/zip.Writer always writes
// honest sizes, so it cannot reach the reader-side cap enforcement at all.
type rawZipEntry struct {
	name     string
	declared uint32
	data     []byte
}

func put16(b *bytes.Buffer, v uint16) {
	var tmp [2]byte
	tmp[0], tmp[1] = byte(v), byte(v>>8)
	b.Write(tmp[:])
}

func put32(b *bytes.Buffer, v uint32) {
	var tmp [4]byte
	tmp[0], tmp[1], tmp[2], tmp[3] = byte(v), byte(v>>8), byte(v>>16), byte(v>>24)
	b.Write(tmp[:])
}

// writeRawZip assembles a store-method ZIP by hand so the declared uncompressed
// sizes can lie about the payload.
func writeRawZip(t *testing.T, entries []rawZipEntry) string {
	t.Helper()
	var buf bytes.Buffer
	type central struct {
		name     string
		crc      uint32
		comp     uint32
		declared uint32
		offset   uint32
	}
	var dir []central

	for _, e := range entries {
		offset := uint32(buf.Len())
		crc := crc32.ChecksumIEEE(e.data)
		buf.WriteString("PK\x03\x04")
		put16(&buf, 20)                  // version needed
		put16(&buf, 0)                   // flags: no data descriptor
		put16(&buf, 0)                   // method: store
		put16(&buf, 0)                   // mod time
		put16(&buf, 0x21)                // mod date
		put32(&buf, crc)                 // crc32
		put32(&buf, uint32(len(e.data))) // compressed size: honest
		put32(&buf, e.declared)          // uncompressed size: possibly a lie
		put16(&buf, uint16(len(e.name))) // name length
		put16(&buf, 0)                   // extra length
		buf.WriteString(e.name)
		buf.Write(e.data)
		dir = append(dir, central{
			name:     e.name,
			crc:      crc,
			comp:     uint32(len(e.data)),
			declared: e.declared,
			offset:   offset,
		})
	}

	cdStart := uint32(buf.Len())
	for _, d := range dir {
		buf.WriteString("PK\x01\x02")
		put16(&buf, 20)                  // version made by
		put16(&buf, 20)                  // version needed
		put16(&buf, 0)                   // flags
		put16(&buf, 0)                   // method
		put16(&buf, 0)                   // mod time
		put16(&buf, 0x21)                // mod date
		put32(&buf, d.crc)               // crc32
		put32(&buf, d.comp)              // compressed size
		put32(&buf, d.declared)          // uncompressed size
		put16(&buf, uint16(len(d.name))) // name length
		put16(&buf, 0)                   // extra length
		put16(&buf, 0)                   // comment length
		put16(&buf, 0)                   // disk number start
		put16(&buf, 0)                   // internal attributes
		put32(&buf, 0)                   // external attributes
		put32(&buf, d.offset)            // local header offset
		buf.WriteString(d.name)
	}
	cdSize := uint32(buf.Len()) - cdStart

	buf.WriteString("PK\x05\x06")
	put16(&buf, 0)
	put16(&buf, 0)
	put16(&buf, uint16(len(dir)))
	put16(&buf, uint16(len(dir)))
	put32(&buf, cdSize)
	put32(&buf, cdStart)
	put16(&buf, 0)

	path := filepath.Join(t.TempDir(), "forged.zip")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A header that understates an entry's size must never push more than the caps
// into the destination, whether the rejection comes from the caps or from the
// zip reader detecting the mismatch.
func TestExtractToRejectsForgedFileSize(t *testing.T) {
	path := writeRawZip(t, []rawZipEntry{
		{name: "1_job.txt", declared: 10, data: bytes.Repeat([]byte("a"), 4096)},
	})
	var buf bytes.Buffer
	_, err := ExtractTo(&buf, path, Limits{MaxEntries: 4, MaxFileBytes: 512, MaxTotalBytes: 2048})
	if err == nil {
		t.Fatal("expected a rejection for a forged entry size")
	}
	if buf.Len() > 512 {
		t.Fatalf("wrote %d bytes past the per-file cap", buf.Len())
	}
}

// Many understated entries must not add up past the total cap either.
func TestExtractToRejectsForgedTotalSize(t *testing.T) {
	var entries []rawZipEntry
	for i := 0; i < 8; i++ {
		entries = append(entries, rawZipEntry{
			name:     fmt.Sprintf("%d_job.txt", i+1),
			declared: 10,
			data:     bytes.Repeat([]byte("a"), 1024),
		})
	}
	path := writeRawZip(t, entries)

	var buf bytes.Buffer
	_, err := ExtractTo(&buf, path, Limits{MaxEntries: 32, MaxFileBytes: 512, MaxTotalBytes: 600})
	if err == nil {
		t.Fatal("expected a rejection for forged entry sizes")
	}
	if buf.Len() > 600 {
		t.Fatalf("wrote %d bytes past the total cap", buf.Len())
	}
}

// ReadZip buffers entries in memory, so it must never accumulate past the total
// cap. Two independent mechanisms guarantee that: archive/zip itself refuses to
// yield more than an entry's declared size (checksumReader returns ErrFormat),
// and validateEntry caps the declared sizes cumulatively. ReadZip's own running
// total is the third line of defence for any future reader that does not clamp.
func TestReadZipRejectsForgedTotalSize(t *testing.T) {
	var entries []rawZipEntry
	for i := 0; i < 8; i++ {
		entries = append(entries, rawZipEntry{
			name:     fmt.Sprintf("%d_job.txt", i+1),
			declared: 10,
			data:     bytes.Repeat([]byte("a"), 1024),
		})
	}
	path := writeRawZip(t, entries)

	// A forged (understated) size is rejected; which layer rejects it is not
	// part of the contract, only that nothing past the caps is ever buffered.
	if _, err := ReadZip(path, Limits{MaxEntries: 32, MaxFileBytes: 2048, MaxTotalBytes: 600}); err == nil {
		t.Fatal("expected a rejection for forged total size")
	}
}

// Honest per-entry sizes that add up past MaxTotalBytes are rejected by the
// declared-size check before any entry is read.
func TestReadZipRejectsTotalOverrun(t *testing.T) {
	var entries []rawZipEntry
	for i := 0; i < 4; i++ {
		entries = append(entries, rawZipEntry{
			name:     fmt.Sprintf("%d_job.txt", i+1),
			declared: 512,
			data:     bytes.Repeat([]byte("a"), 512),
		})
	}
	path := writeRawZip(t, entries)
	_, err := ReadZip(path, Limits{MaxEntries: 32, MaxFileBytes: 1024, MaxTotalBytes: 600})
	if err == nil {
		t.Fatal("expected a rejection for a total overrun")
	}
	if !strings.Contains(err.Error(), "expands beyond") {
		t.Fatalf("err = %v, want a total-cap rejection", err)
	}
}

// A single entry whose declared size is small but whose payload is large is
// rejected by the per-file cap in both readers.
func TestReadZipRejectsForgedFileSize(t *testing.T) {
	path := writeRawZip(t, []rawZipEntry{
		{name: "1_job.txt", declared: 10, data: bytes.Repeat([]byte("a"), 4096)},
	})
	if _, err := ReadZip(path, Limits{MaxEntries: 4, MaxFileBytes: 512, MaxTotalBytes: 2048}); err == nil {
		t.Fatal("expected a rejection for a forged entry size")
	}
}

// Two entries that each exactly fill the per-file cap must still be joined by
// one newline: the separator is not part of either entry's budget.
func TestExtractToSeparatorNotChargedToEntryCap(t *testing.T) {
	cap := 4
	path := writeZip(t, func(zw *zip.Writer) {
		addFile(t, zw, "1_a.txt", []byte("aaaa"), 0)
		addFile(t, zw, "2_b.txt", []byte("bbbb"), 0)
	})
	var buf bytes.Buffer
	stats, err := ExtractTo(&buf, path, Limits{MaxEntries: 4, MaxFileBytes: int64(cap), MaxTotalBytes: 1024})
	if err != nil {
		t.Fatalf("err = %v, want nil (the separator is not entry content)", err)
	}
	if got, want := buf.String(), "aaaa\nbbbb"; got != want {
		t.Fatalf("joined = %q, want %q", got, want)
	}
	if want := int64(8); stats.Bytes != want {
		t.Fatalf("stats.Bytes = %d, want %d (separators excluded)", stats.Bytes, want)
	}
}

// The separator budget is bounded too: even a hostile archive whose every
// entry is followed by a separator can never write more than the total cap
// plus one separator per entry into the destination.
func TestExtractToSeparatorBudgetBounded(t *testing.T) {
	var entries []rawZipEntry
	for i := 0; i < 8; i++ {
		entries = append(entries, rawZipEntry{
			name:     fmt.Sprintf("%d_job.txt", i+1),
			declared: 1,
			data:     []byte("a"),
		})
	}
	path := writeRawZip(t, entries)
	var buf bytes.Buffer
	_, err := ExtractTo(&buf, path, Limits{MaxEntries: 8, MaxFileBytes: 16, MaxTotalBytes: 8})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if limit := 8 + 8; buf.Len() > limit {
		t.Fatalf("wrote %d bytes, over the %d bound", buf.Len(), limit)
	}
}
