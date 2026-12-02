package fsutil

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

// linkDir creates a directory link, preferring a symlink and falling back to a
// Windows junction, which needs no elevation. It reports whether the link exists.
func linkDir(t *testing.T, target, link string) bool {
	t.Helper()
	if err := os.Symlink(target, link); err == nil {
		return true
	}
	if runtime.GOOS == "windows" {
		if err := exec.Command("cmd", "/c", "mklink", "/J", link, target).Run(); err == nil {
			return true
		}
	}
	return false
}

// A protected directory reached through a link is the same location, not a
// different one: the guard must compare resolved paths, not spellings.
func TestGuardReplaceableThroughLink(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, "cache")
	if err := os.MkdirAll(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link-to-cache")
	if !linkDir(t, cache, link) {
		t.Skip("symlinks and junctions unavailable")
	}
	// The target is the link, the protected path is the real directory...
	if err := GuardReplaceable(link, cache); err == nil {
		t.Fatal("a link to a protected directory was accepted")
	}
	// ...and the reverse spelling must be refused just the same.
	if err := GuardReplaceable(cache, link); err == nil {
		t.Fatal("a protected directory spelled only through a link was accepted")
	}
	// An unrelated path under the same parent stays usable.
	if err := GuardReplaceable(filepath.Join(dir, "report"), cache); err != nil {
		t.Fatalf("unrelated target refused: %v", err)
	}
	// A tail that does not exist yet still resolves through the link above it,
	// which is what an export target looks like.
	if got, want := resolveExisting(filepath.Join(link, "report")), filepath.Join(cache, "report"); !samePathOrEqual(got, want) {
		t.Fatalf("resolveExisting(link/report) = %q, want %q", got, want)
	}
}

// samePathOrEqual compares two paths, tolerating the 8.3/case aliases that a
// directory link can introduce on Windows.
func samePathOrEqual(a, b string) bool {
	if a == b {
		return true
	}
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	return errA != nil || errB != nil || os.SameFile(ia, ib)
}

func TestCopyBufferPool(t *testing.T) {
	b := GetBuffer()
	if len(b) != CopyBufferSize {
		t.Fatalf("buffer length = %d, want %d", len(b), CopyBufferSize)
	}
	b[0] = 'x'
	PutBuffer(b)
	// A recycled buffer is at least usable and correctly sized; its contents are
	// deliberately unspecified.
	if got := GetBuffer(); len(got) != CopyBufferSize {
		t.Fatalf("recycled buffer length = %d, want %d", len(got), CopyBufferSize)
	}
	// Wrong-sized buffers are dropped instead of pinning memory in the pool.
	PutBuffer(make([]byte, 8))
	if got := GetBuffer(); len(got) != CopyBufferSize {
		t.Fatalf("pool served a short buffer: %d", len(got))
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
