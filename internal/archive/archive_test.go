package archive

import (
	"archive/zip"
	"bytes"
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
	invalid := []string{"", "../evil.log", "/abs/evil.log", "C:/evil.log", "a/../../evil.log", "nul\x00.log"}
	for _, name := range invalid {
		if err := SafeEntryName(name); err == nil {
			t.Fatalf("SafeEntryName(%q) = nil, want error", name)
		}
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

func TestExtractToEnforcesSizeDuringStreaming(t *testing.T) {
	path := writeZip(t, func(zw *zip.Writer) {
		addFile(t, zw, "big.txt", bytes.Repeat([]byte("a"), 4096), 0)
	})
	var buf bytes.Buffer
	_, err := ExtractTo(&buf, path, Limits{MaxEntries: 4, MaxFileBytes: 512, MaxTotalBytes: 2048})
	if err == nil {
		t.Fatal("expected a size error")
	}
	if buf.Len() > 512 {
		t.Fatalf("wrote %d bytes past the cap", buf.Len())
	}
}
