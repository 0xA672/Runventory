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
func GuardReplaceable(target string, protected ...string) error {
	if strings.TrimSpace(target) == "" {
		return errors.New("target is empty")
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	abs = filepath.Clean(abs)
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
		pa = filepath.Clean(pa)
		if abs == pa {
			return fmt.Errorf("refusing to replace %s: it is %s", abs, pa)
		}
		if IsWithin(pa, abs) {
			return fmt.Errorf("refusing to replace %s: it contains %s", abs, pa)
		}
	}
	return nil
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
