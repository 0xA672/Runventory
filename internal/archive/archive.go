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

func (l Limits) withDefaults() Limits {
	if l.MaxEntries <= 0 || l.MaxFileBytes <= 0 || l.MaxTotalBytes <= 0 {
		d := DefaultLimits()
		if l.MaxEntries <= 0 {
			l.MaxEntries = d.MaxEntries
		}
		if l.MaxFileBytes <= 0 {
			l.MaxFileBytes = d.MaxFileBytes
		}
		if l.MaxTotalBytes <= 0 {
			l.MaxTotalBytes = d.MaxTotalBytes
		}
	}
	return l
}

// File is one extracted archive entry.
type File struct {
	Name string
	Data []byte
}

// Stats summarizes a streamed extraction.
type Stats struct {
	Entries int
	Bytes   int64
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

func validateEntry(f *zip.File, lim Limits, total int64) error {
	if err := SafeEntryName(f.Name); err != nil {
		return fmt.Errorf("unsafe archive entry: %w", err)
	}
	if f.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("unsafe archive entry %q: symlink", f.Name)
	}
	if int64(f.UncompressedSize64) > lim.MaxFileBytes {
		return fmt.Errorf("archive entry %q exceeds %d bytes", f.Name, lim.MaxFileBytes)
	}
	if total+int64(f.UncompressedSize64) > lim.MaxTotalBytes {
		return fmt.Errorf("archive expands beyond %d bytes", lim.MaxTotalBytes)
	}
	return nil
}

// ReadZip extracts a ZIP file from disk into memory, validating every entry.
// It is intended for tests and small archives; log retrieval uses ExtractTo.
func ReadZip(path string, lim Limits) ([]File, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("open zip: %w", err)
	}
	defer zr.Close()
	lim = lim.withDefaults()

	var (
		files []File
		total int64
	)
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if err := validateEntry(f, lim, total); err != nil {
			return nil, err
		}
		if len(files) >= lim.MaxEntries {
			return nil, fmt.Errorf("archive has more than %d entries", lim.MaxEntries)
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
		files = append(files, File{Name: f.Name, Data: data})
	}
	return files, nil
}

// ExtractTo streams the archive's entries into dst in archive order.
//
// Entry boundaries are made explicit with a single newline: when an entry does
// not end with one, a newline is inserted before the next entry. Nothing else
// is rewritten, and no headers are added.
func ExtractTo(dst io.Writer, path string, lim Limits) (Stats, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return Stats{}, fmt.Errorf("open zip: %w", err)
	}
	defer zr.Close()
	lim = lim.withDefaults()

	var (
		stats Stats
		last  byte
		sink  = &lastByteWriter{w: dst, last: &last}
	)
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if err := validateEntry(f, lim, stats.Bytes); err != nil {
			return stats, err
		}
		if stats.Entries >= lim.MaxEntries {
			return stats, fmt.Errorf("archive has more than %d entries", lim.MaxEntries)
		}
		if stats.Entries > 0 && last != '\n' {
			if _, err := sink.Write([]byte{'\n'}); err != nil {
				return stats, err
			}
		}
		rc, err := f.Open()
		if err != nil {
			return stats, fmt.Errorf("read archive entry %q: %w", f.Name, err)
		}
		n, copyErr := io.Copy(sink, io.LimitReader(rc, lim.MaxFileBytes+1))
		rc.Close()
		if copyErr != nil {
			return stats, fmt.Errorf("read archive entry %q: %w", f.Name, copyErr)
		}
		if n > lim.MaxFileBytes {
			return stats, fmt.Errorf("archive entry %q exceeds %d bytes", f.Name, lim.MaxFileBytes)
		}
		stats.Bytes += n
		if stats.Bytes > lim.MaxTotalBytes {
			return stats, fmt.Errorf("archive expands beyond %d bytes", lim.MaxTotalBytes)
		}
		stats.Entries++
	}
	return stats, nil
}

type lastByteWriter struct {
	w    io.Writer
	last *byte
}

func (l *lastByteWriter) Write(p []byte) (int, error) {
	n, err := l.w.Write(p)
	if n > 0 {
		*l.last = p[n-1]
	}
	return n, err
}
