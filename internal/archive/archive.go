// Package archive reads ZIP log archives defensively.
package archive

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"

	"github.com/0xA672/rnv/internal/fsutil"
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
		// A name Windows cannot represent would fail at extraction time on that
		// platform and silently alias a device elsewhere. Log archives never need
		// one, so reject it here rather than at the writer.
		if fsutil.IsWindowsReservedName(part) {
			return fmt.Errorf("reserved device name %q in %q", part, name)
		}
	}
	return nil
}

// isDirEntry reports whether an archive entry names a directory. It checks the
// name first, which is always present and needs no allocation, before falling
// back to the decoded mode. Zip writers mark directories with a trailing
// separator.
func isDirEntry(f *zip.File) bool {
	if name := f.Name; name != "" {
		if last := name[len(name)-1]; last == '/' || last == '\\' {
			return true
		}
	}
	return f.Mode()&fs.ModeDir != 0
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
		if isDirEntry(f) {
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
		// validateEntry only saw the declared size, which an archive can forge.
		// This check is the actual-bytes enforcement for ReadZip; ExtractTo
		// enforces the same bound structurally through capWriter.
		if total > lim.MaxTotalBytes {
			return nil, fmt.Errorf("archive expands beyond %d bytes", lim.MaxTotalBytes)
		}
		files = append(files, File{Name: f.Name, Data: data})
	}
	return files, nil
}

// Sentinel errors raised by capWriter. ExtractTo maps them to the entry-aware
// messages callers see.
var (
	errFileCap  = errors.New("entry exceeds the per-file size cap")
	errTotalCap = errors.New("archive exceeds the total size cap")
)

// capWriter enforces both size caps before any byte reaches the destination, so
// a cap violation can never leak more than the cap itself into dst. This makes
// the bound structural rather than a property of the checks that follow the
// copy (and independent of how the zip reader treats declared sizes).
//
// Entry content and the newline that separates two entries are accounted
// separately: a separator belongs to the archive, not to the entry that follows
// it, so two entries that each exactly fill MaxFileBytes are still joinable and
// Stats.Bytes reports entry content only.
type capWriter struct {
	w          io.Writer
	fileLeft   int64
	totalLeft  int64
	entryBytes int64
	// sepLeft is the archive-wide budget for separators. It is bounded so the
	// total written into dst can never exceed MaxTotalBytes + MaxEntries.
	sepLeft int64
	err     error
}

// beginEntry starts a new entry: the per-file budget is restored, the total
// budget is not. A terminal cap error is deliberately not cleared.
func (c *capWriter) beginEntry(fileCap int64) {
	c.fileLeft = fileCap
	c.entryBytes = 0
}

// writeSeparator writes one entry-separator newline, charged to the archive's
// separator budget rather than to the entry being started.
func (c *capWriter) writeSeparator(p []byte) error {
	if c.err != nil {
		return c.err
	}
	if int64(len(p)) > c.sepLeft {
		c.err = errTotalCap
		return c.err
	}
	m, err := c.w.Write(p)
	c.sepLeft -= int64(m)
	if err != nil {
		c.err = err
	}
	return err
}

func (c *capWriter) Write(p []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	allowed := int64(len(p))
	overFile := allowed > c.fileLeft
	if overFile {
		allowed = c.fileLeft
	}
	overTotal := allowed > c.totalLeft
	if overTotal {
		allowed = c.totalLeft
	}
	m, err := c.w.Write(p[:allowed])
	c.fileLeft -= int64(m)
	c.totalLeft -= int64(m)
	c.entryBytes += int64(m)
	if err != nil {
		// A failed underlying write is terminal: recording it keeps later calls
		// from writing into a stream that already reported failure.
		c.err = err
		return m, err
	}
	switch {
	case overFile:
		c.err = errFileCap
	case overTotal:
		c.err = errTotalCap
	}
	if c.err != nil {
		return m, c.err
	}
	return m, nil
}

func capError(err error, name string, lim Limits) error {
	switch {
	case errors.Is(err, errFileCap):
		return fmt.Errorf("archive entry %q exceeds %d bytes", name, lim.MaxFileBytes)
	case errors.Is(err, errTotalCap):
		return fmt.Errorf("archive expands beyond %d bytes", lim.MaxTotalBytes)
	default:
		return fmt.Errorf("read archive entry %q: %w", name, err)
	}
}

// ExtractTo streams the archive's entries into dst in archive order.
//
// Entry boundaries are made explicit with a single newline: when an entry does
// not end with one, a newline is inserted before the next entry. Nothing else
// is rewritten, and no headers are added.
//
// Both size caps are enforced while writing, so dst never receives more than
// MaxTotalBytes. On error dst may hold a partial prefix bounded by the caps;
// callers that need all-or-nothing must write to a scratch file first.
func ExtractTo(dst io.Writer, path string, lim Limits) (Stats, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return Stats{}, fmt.Errorf("open zip: %w", err)
	}
	defer zr.Close()
	lim = lim.withDefaults()

	var stats Stats
	out := &fsutil.LastByteWriter{W: dst}
	sink := &capWriter{
		w:         out,
		totalLeft: lim.MaxTotalBytes,
		// One separator per entry boundary; bounding it keeps the total
		// written into dst within MaxTotalBytes + MaxEntries.
		sepLeft: int64(lim.MaxEntries) + 1,
	}
	// One pooled buffer for every entry: otherwise io.Copy allocates a buffer per
	// entry, and every extraction of the same size pays for it again.
	buf := fsutil.GetBuffer()
	defer fsutil.PutBuffer(buf)

	for _, f := range zr.File {
		// A directory entry (or one whose trailing separator marks it as such)
		// is not content: skipping it before any allocation keeps a hostile
		// archive full of directory entries from costing a FileInfo per entry.
		if isDirEntry(f) {
			continue
		}
		if err := validateEntry(f, lim, stats.Bytes); err != nil {
			return stats, err
		}
		if stats.Entries >= lim.MaxEntries {
			return stats, fmt.Errorf("archive has more than %d entries", lim.MaxEntries)
		}
		// Join on content actually written: an empty leading entry contributes
		// no boundary of its own, so it must not inject a newline either.
		if stats.Bytes > 0 && out.Last != '\n' {
			if err := sink.writeSeparator(newline); err != nil {
				return stats, capError(err, f.Name, lim)
			}
		}
		sink.beginEntry(lim.MaxFileBytes)
		rc, err := f.Open()
		if err != nil {
			return stats, fmt.Errorf("read archive entry %q: %w", f.Name, err)
		}
		_, copyErr := io.CopyBuffer(sink, rc, buf)
		rc.Close()
		stats.Bytes += sink.entryBytes
		if copyErr != nil {
			return stats, capError(copyErr, f.Name, lim)
		}
		stats.Entries++
	}
	return stats, nil
}

var newline = []byte{'\n'}
