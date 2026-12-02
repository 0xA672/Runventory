// Package fsutil contains small filesystem helpers shared by the cache and
// report writers.
package fsutil

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// dirPerm is used for directories that may contain CI logs, which routinely
// echo secrets. Files are created through os.CreateTemp and are 0600.
const dirPerm = 0o700

// WriteFileAtomic writes data to path through a temporary file in the same
// directory followed by a rename, so readers never observe a partial file.
func WriteFileAtomic(path string, data []byte) error {
	_, err := WriteStreamAtomic(path, func(w io.Writer) (int64, error) {
		n, writeErr := w.Write(data)
		return int64(n), writeErr
	})
	return err
}

// WriteStreamAtomic streams content produced by write into path atomically and
// returns the number of bytes written.
func WriteStreamAtomic(path string, write func(io.Writer) (int64, error)) (written int64, err error) {
	dir := filepath.Dir(path)
	if err = os.MkdirAll(dir, dirPerm); err != nil {
		return 0, err
	}
	f, err := os.CreateTemp(dir, ".rnv-tmp-*")
	if err != nil {
		return 0, err
	}
	tmp := f.Name()
	committed := false
	defer func() {
		if !committed {
			f.Close()
			os.Remove(tmp)
		}
	}()
	written, err = write(f)
	if err != nil {
		return 0, err
	}
	if err = f.Sync(); err != nil {
		return 0, err
	}
	if err = f.Close(); err != nil {
		return 0, err
	}
	if err = os.Rename(tmp, path); err != nil {
		return 0, err
	}
	committed = true
	// Best effort: persist the directory entry itself. Not supported on every
	// platform (Windows cannot fsync a directory), so failures are ignored.
	SyncDir(dir)
	return written, nil
}

// CopyBufferSize is the buffer size for log-sized stream copies. It is large
// enough that per-write overhead disappears on multi-megabyte logs and still
// small enough to stay cache-friendly.
const CopyBufferSize = 256 << 10

// copyBufferPool recycles stream-copy buffers. Every export of a 30-job run
// allocates ~7.5 MiB of short-lived 256 KiB buffers for no reason: the size is
// fixed and the buffer never escapes the copy.
var copyBufferPool = sync.Pool{
	New: func() any {
		b := make([]byte, CopyBufferSize)
		return &b
	},
}

// GetBuffer returns a CopyBufferSize scratch buffer for io.CopyBuffer. Return it
// with PutBuffer; buffers are not zeroed, and callers must not retain them.
func GetBuffer() []byte {
	return *copyBufferPool.Get().(*[]byte)
}

// PutBuffer returns a buffer obtained from GetBuffer. A buffer of another size is
// dropped rather than pooled, so a one-off large copy cannot pin memory here.
func PutBuffer(b []byte) {
	if cap(b) != CopyBufferSize {
		return
	}
	b = b[:CopyBufferSize]
	copyBufferPool.Put(&b)
}

// LastByteWriter records how many bytes passed through it and the final byte, so
// a stream can be terminated with a newline without holding it in memory. It is
// shared by log streaming, report export and archive extraction so the three
// paths cannot drift apart.
type LastByteWriter struct {
	W    io.Writer
	N    int64
	Last byte
}

func (l *LastByteWriter) Write(p []byte) (int, error) {
	n, err := l.W.Write(p)
	if n > 0 {
		l.Last = p[n-1]
		l.N += int64(n)
	}
	return n, err
}

// SyncDir flushes a directory entry to stable storage where the platform
// supports it. Errors are ignored by callers because the rename already
// happened.
func SyncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// GuardReplaceable rejects a target whose replacement would destroy the
// filesystem root, the working directory, or any protected path (for example
// the cache directory). It is shared by export and cache clearing.
//
// Comparison happens on resolved paths: a symlink, a junction or a differently
// spelled alias of a protected directory is the same location, and a purely
// lexical check would let `/cache` and `/link-to-cache` look distinct. The check
// is still a point-in-time decision — the caller's rename is what makes the
// replacement atomic — but resolving first closes the alias hole that a lexical
// comparison leaves open.
func GuardReplaceable(target string, protected ...string) error {
	if strings.TrimSpace(target) == "" {
		return errors.New("target is empty")
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	abs = resolveExisting(abs)
	if filepath.Dir(abs) == abs {
		return fmt.Errorf("refusing to replace filesystem root %s", abs)
	}
	paths := append([]string{}, protected...)
	if cwd, err := os.Getwd(); err == nil {
		paths = append(paths, cwd)
	}
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		pa, err := filepath.Abs(p)
		if err != nil {
			continue
		}
		pa = resolveExisting(pa)
		if samePath(abs, pa) {
			return fmt.Errorf("refusing to replace %s: it is %s", abs, pa)
		}
		if IsWithin(pa, abs) {
			return fmt.Errorf("refusing to replace %s: it contains %s", abs, pa)
		}
	}
	return nil
}

// resolveExisting returns p with its existing prefix resolved through symlinks,
// keeping any not-yet-created tail in place: an export target usually does not
// exist, but the directories above it do and may be linked.
func resolveExisting(p string) string {
	p = filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(resolved)
	}
	rest := ""
	cur := p
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Clean(filepath.Join(resolved, rest))
		}
	}
}

// samePath reports whether two absolute paths name the same location. When both
// exist the filesystem decides, which also catches hard links, 8.3 short names
// and case-insensitive aliases that no string comparison can see; otherwise the
// resolved spellings are compared.
func samePath(a, b string) bool {
	if a == b {
		return true
	}
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	if errA == nil && errB == nil {
		return os.SameFile(ia, ib)
	}
	return false
}

// IsWithin reports whether path is inside root (exclusive).
func IsWithin(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	if rel == "." {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// IsWindowsReservedName reports whether s names a reserved Windows device. The
// reserves apply with an extension too: NUL.txt is still NUL, and a name is
// unrepresentable on Windows whatever the current platform is. Callers that
// derive an on-disk name from untrusted input (repository names, archive
// entries) use it so the cache they write cannot be unusable on Windows.
func IsWindowsReservedName(s string) bool {
	base := s
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	// Windows reserves these names in any case, and callers no longer always hand
	// over a lowercased component.
	base = strings.ToLower(base)
	switch base {
	case "con", "prn", "aux", "nul":
		return true
	}
	if len(base) == 4 {
		prefix := base[:3]
		if (prefix == "com" || prefix == "lpt") && base[3] >= '1' && base[3] <= '9' {
			return true
		}
	}
	return false
}

// Exists reports whether path names an existing file or directory.
func Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// IsDir reports whether path is an existing directory.
func IsDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// DirSize returns the number of regular files and their total size beneath
// root. Missing directories yield zero values and no error.
func DirSize(root string) (files int, bytes int64, err error) {
	err = filepath.WalkDir(root, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		files++
		bytes += info.Size()
		return nil
	})
	if err != nil && errors.Is(err, fs.ErrNotExist) {
		return 0, 0, nil
	}
	return files, bytes, err
}
