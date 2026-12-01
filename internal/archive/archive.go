// Package archive reads ZIP log archives defensively.
package archive

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
)

// Limits bounds archive processing so a hostile or corrupt archive cannot
// exhaust memory or disk.
type Limits struct {
	MaxEntries    int
	MaxFileBytes  int64
	MaxTotalBytes int64
}

// DefaultLimits is generous for CI logs yet bounded.
func DefaultLimits() Limits {
	return Limits{MaxEntries: 512, MaxFileBytes: 128 << 20, MaxTotalBytes: 256 << 20}
}

// File is one extracted archive entry.
type File struct {
	Name string
	Data []byte
}

// SafeEntryName rejects archive entries that could escape the extraction root
// or that no log archive should contain.
func SafeEntryName(name string) error {
	if name == "" {
		return errors.New("empty entry name")
	}
	if strings.ContainsRune(name, 0) {
		return errors.New("NUL byte in entry name")
	}
	n := strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(n, "/") {
		return fmt.Errorf("absolute path %q", name)
	}
	if len(n) >= 2 && n[1] == ':' {
		return fmt.Errorf("drive-qualified path %q", name)
	}
	for _, part := range strings.Split(n, "/") {
		if part == ".." {
			return fmt.Errorf("path traversal in %q", name)
		}
	}
	return nil
}

// ReadZip extracts a ZIP file from disk, validating every entry. Symlinked
// entries are rejected because logs are never symlinks.
func ReadZip(path string, lim Limits) ([]File, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("open zip: %w", err)
	}
	defer zr.Close()
	if lim.MaxEntries <= 0 {
		lim = DefaultLimits()
	}
	var (
		files []File
		total int64
	)
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if err := SafeEntryName(f.Name); err != nil {
			return nil, fmt.Errorf("unsafe archive entry: %w", err)
		}
		if f.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("unsafe archive entry %q: symlink", f.Name)
		}
		if len(files) >= lim.MaxEntries {
			return nil, fmt.Errorf("archive has more than %d entries", lim.MaxEntries)
		}
		if int64(f.UncompressedSize64) > lim.MaxFileBytes {
			return nil, fmt.Errorf("archive entry %q exceeds %d bytes", f.Name, lim.MaxFileBytes)
		}
		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("read archive entry %q: %w", f.Name, err)
		}
		data, readErr := io.ReadAll(io.LimitReader(rc, lim.MaxFileBytes+1))
		rc.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read archive entry %q: %w", f.Name, readErr)
		}
		if int64(len(data)) > lim.MaxFileBytes {
			return nil, fmt.Errorf("archive entry %q exceeds %d bytes", f.Name, lim.MaxFileBytes)
		}
		total += int64(len(data))
		if total > lim.MaxTotalBytes {
			return nil, fmt.Errorf("archive expands beyond %d bytes", lim.MaxTotalBytes)
		}
		files = append(files, File{Name: f.Name, Data: data})
	}
	return files, nil
}
