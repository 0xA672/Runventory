package fsutil

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteFileAtomicAndOverwrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "deeper", "file.txt")
	if err := WriteFileAtomic(path, []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(path, []byte("two")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "two" {
		t.Fatalf("content = %q", data)
	}
	// No temporary files may be left behind.
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".rnv-tmp-") {
			t.Fatalf("leftover temporary file %s", e.Name())
		}
	}
}

// A failing writer must not leave a partial file at the destination, and must
// not leave its staging file behind either.
func TestWriteStreamAtomicFailureLeavesNoTrace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file.txt")
	_, err := WriteStreamAtomic(path, func(w io.Writer) (int64, error) {
		w.Write([]byte("partial"))
		return 6, errors.New("boom")
	})
	if err == nil {
		t.Fatal("expected the write error")
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("destination exists after a failed write: %v", statErr)
	}
	entries, readErr := os.ReadDir(dir)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("leftover files: %v", entries)
	}
}

func TestGuardReplaceable(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root := string(filepath.Separator)
	rejected := []string{
		"",
		"   ",
		root,
		".",
		"..",
		cwd,
		filepath.Dir(cwd),
	}
	for _, target := range rejected {
		if err := GuardReplaceable(target); err == nil {
			t.Fatalf("GuardReplaceable(%q) = nil, want an error", target)
		}
	}

	dir := t.TempDir()
	// A target that merely shares a prefix with cwd is not inside it; only a
	// real ancestor is refused.
	outside := filepath.Join(dir, "report")
	if err := GuardReplaceable(outside); err != nil {
		t.Fatalf("GuardReplaceable(%q) = %v, want nil", outside, err)
	}
	// However, a path inside the working directory is fine to create...
	inside := filepath.Join(cwd, "some-export-dir")
	if err := GuardReplaceable(inside); err != nil {
		t.Fatalf("GuardReplaceable(%q) = %v, want nil", inside, err)
	}
	// ...but a protected path and anything containing it are not.
	protected := filepath.Join(dir, "cache")
	if err := GuardReplaceable(protected, protected); err == nil {
		t.Fatal("protected target accepted")
	}
	if err := GuardReplaceable(dir, protected); err == nil {
		t.Fatal("target containing a protected path accepted")
	}
	if err := GuardReplaceable(protected, filepath.Join(dir, "other")); err != nil {
		t.Fatalf("unrelated protected path made the target unsafe: %v", err)
	}
}

func TestIsWithin(t *testing.T) {
	cases := []struct {
		path, root string
		want       bool
	}{
		{"/a/b", "/a", true},
		{"/a", "/a", false},
		{"/a", "/a/b", false},
		{"/ab", "/a", false},
		{"/a/b/c", "/a", true},
	}
	for _, tc := range cases {
		if got := IsWithin(tc.path, tc.root); got != tc.want {
			t.Fatalf("IsWithin(%q, %q) = %v, want %v", tc.path, tc.root, got, tc.want)
		}
	}
}

func TestDirSize(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("12345"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files, bytes, err := DirSize(dir)
	if err != nil {
		t.Fatal(err)
	}
	if files != 2 || bytes != 10 {
		t.Fatalf("files = %d bytes = %d, want 2 and 10", files, bytes)
	}
	files, bytes, err = DirSize(filepath.Join(dir, "missing"))
	if err != nil {
		t.Fatalf("missing directory: %v", err)
	}
	if files != 0 || bytes != 0 {
		t.Fatalf("missing directory: files = %d bytes = %d", files, bytes)
	}
}
