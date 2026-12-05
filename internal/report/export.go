package report

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/0xA672/rnv/internal/fsutil"
)

// ErrExportExists means the export target already exists and Force was not set.
var ErrExportExists = errors.New("export target already exists")

// defaultExportConcurrency bounds how many job logs are fetched and written at
// once when the caller expresses no preference. Logs are network-bound, but a
// modest cap keeps burst load from tripping GitHub's secondary rate limits.
const defaultExportConcurrency = 4

// maxExportConcurrency caps what a caller may ask for. It matches the CLI's
// --concurrency range: past this the limit imposed by GitHub is reached sooner
// than the extra parallelism helps.
const maxExportConcurrency = 8

// ExportOptions controls report export.
type ExportOptions struct {
	// Dir is the target directory, or the target file for a single job export.
	Dir string
	// Force replaces an existing target.
	Force bool
	// Concurrency bounds how many job logs are fetched and written at once.
	// Zero means the default; values are clamped to [1, maxExportConcurrency].
	Concurrency int
	// Read streams the raw log bytes for a job ID. The caller must be able to
	// serve each requested job; the reader is closed by the exporter.
	Read func(jobID int64) (io.ReadCloser, error)
	// SingleJobID, when non-zero, exports only that job as a raw log file.
	SingleJobID int64
	// Protected lists paths that the export target must never be, delete, or
	// contain (typically the cache directory).
	Protected []string
}

// workers reports how many log transfers to run in parallel.
func (o ExportOptions) workers() int {
	switch {
	case o.Concurrency < 1:
		return defaultExportConcurrency
	case o.Concurrency > maxExportConcurrency:
		return maxExportConcurrency
	}
	return o.Concurrency
}

// ExportSummary reports what was written.
type ExportSummary struct {
	Path        string
	Single      bool
	Files       []string
	Bytes       int64
	Unavailable []string
	Jobs        int
}

// Write exports a report. Directory exports are assembled in a temporary
// directory and moved into place, so an interrupted export never looks complete.
func Write(r *Report, opt ExportOptions) (ExportSummary, error) {
	if strings.TrimSpace(opt.Dir) == "" {
		return ExportSummary{}, errors.New("export target is empty")
	}
	if opt.Read == nil {
		return ExportSummary{}, errors.New("no log reader provided")
	}
	if opt.SingleJobID != 0 {
		return writeSingle(r, opt)
	}
	return writeDir(r, opt)
}

func writeSingle(r *Report, opt ExportOptions) (ExportSummary, error) {
	var job *Job
	for i := range r.Jobs {
		if r.Jobs[i].ID == opt.SingleJobID {
			job = &r.Jobs[i]
			break
		}
	}
	if job == nil {
		return ExportSummary{}, fmt.Errorf("job %d is not part of this report", opt.SingleJobID)
	}
	target := filepath.Clean(opt.Dir)
	if fsutil.IsDir(target) {
		return ExportSummary{}, fmt.Errorf("%s is a directory; pass a file path", target)
	}
	if err := fsutil.GuardReplaceable(target, opt.Protected...); err != nil {
		return ExportSummary{}, err
	}
	if fsutil.Exists(target) && !opt.Force {
		return ExportSummary{}, fmt.Errorf("%w: %s (use --force to overwrite)", ErrExportExists, target)
	}
	// Match writeDir semantics: create the parent rather than failing later.
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return ExportSummary{}, err
	}
	rc, err := opt.Read(job.ID)
	if err != nil {
		return ExportSummary{}, fmt.Errorf("read log for %s: %w", job.Name, err)
	}
	defer rc.Close()
	written, err := fsutil.WriteStreamAtomic(target, func(w io.Writer) (int64, error) {
		return io.Copy(w, rc)
	})
	if err != nil {
		return ExportSummary{}, err
	}
	return ExportSummary{
		Path:   target,
		Single: true,
		Files:  []string{filepath.Base(target)},
		Bytes:  written,
		Jobs:   1,
	}, nil
}

// PrepareExport assigns report-relative log paths to jobs with usable logs and
// points their findings at the same files.
func (r *Report) PrepareExport() {
	slugs := uniqueSlugs(r.Jobs)
	for i := range r.Jobs {
		j := &r.Jobs[i]
		switch j.LogStatus {
		case string(LogStatusMissing), string(LogStatusFailed), string(LogStatusNotRetrieved), "":
			continue
		}
		j.LogFile = "jobs/" + slugs[j.ID] + ".log"
		for k := range j.Findings {
			j.Findings[k].Source = j.LogFile
		}
	}
}

func writeDir(r *Report, opt ExportOptions) (ExportSummary, error) {
	r.PrepareExport()
	target := filepath.Clean(opt.Dir)
	if err := fsutil.GuardReplaceable(target, opt.Protected...); err != nil {
		return ExportSummary{}, err
	}
	if fsutil.Exists(target) && !opt.Force {
		return ExportSummary{}, fmt.Errorf("%w: %s (use --force to overwrite)", ErrExportExists, target)
	}
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return ExportSummary{}, err
	}
	sweepStaleTempDirs(parent)
	tmp, err := os.MkdirTemp(parent, ".rnv-export-*")
	if err != nil {
		return ExportSummary{}, err
	}
	committed := false
	defer func() {
		if !committed {
			os.RemoveAll(tmp)
		}
	}()

	jobsDir := filepath.Join(tmp, "jobs")
	if err := os.MkdirAll(jobsDir, 0o700); err != nil {
		return ExportSummary{}, err
	}

	summary := ExportSummary{Path: target}
	written := make(map[string]bool, len(r.Jobs))

	// Phase 1: stream each log straight to its authoritative file. Jobs are
	// independent and the cost is network-bound, so fan out with bounded
	// concurrency. Each worker writes its own file and records into its own
	// slot; aggregation below stays in report order, so output is deterministic.
	type phase1Result struct {
		file    string
		bytes   int64
		readErr error
		err     error
	}
	results := make([]phase1Result, len(r.Jobs))
	sem := make(chan struct{}, opt.workers())
	var wg sync.WaitGroup
	for i := range r.Jobs {
		job := &r.Jobs[i]
		if job.LogFile == "" {
			continue
		}
		wg.Add(1)
		go func(i int, job Job) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			rc, readErr := opt.Read(job.ID)
			if readErr != nil {
				results[i] = phase1Result{readErr: readErr}
				return
			}
			defer rc.Close()
			n, copyErr := fsutil.WriteStreamAtomic(filepath.Join(jobsDir, filepath.Base(job.LogFile)), func(w io.Writer) (int64, error) {
				return io.Copy(w, rc)
			})
			results[i] = phase1Result{file: job.LogFile, bytes: n, err: copyErr}
		}(i, *job)
	}
	wg.Wait()

	for i := range r.Jobs {
		job := &r.Jobs[i]
		if job.LogFile == "" {
			summary.Unavailable = append(summary.Unavailable, job.Name+": "+orDash(job.LogReason))
			continue
		}
		res := results[i]
		switch {
		case res.readErr != nil:
			summary.Unavailable = append(summary.Unavailable, job.Name+": "+res.readErr.Error())
		case res.err != nil:
			summary.Unavailable = append(summary.Unavailable, job.Name+": "+res.err.Error())
		default:
			written[res.file] = true
			summary.Files = append(summary.Files, res.file)
			summary.Bytes += res.bytes
			summary.Jobs++
		}
	}

	// Phase 2: derive full.log from the files just written.
	fullBytes, err := writeFullLog(filepath.Join(tmp, "full.log"), jobsDir, r, written)
	if err != nil {
		return ExportSummary{}, err
	}
	summary.Files = append(summary.Files, "full.log")
	summary.Bytes += fullBytes

	// Metadata is the completion marker: it must never reference a log file
	// that was not written.
	for i := range r.Jobs {
		j := &r.Jobs[i]
		if j.LogFile != "" && !written[j.LogFile] {
			j.LogFile = ""
			for k := range j.Findings {
				j.Findings[k].Source = ""
			}
		}
	}

	md := []byte(r.Markdown())
	if err := fsutil.WriteFileAtomic(filepath.Join(tmp, "summary.md"), md); err != nil {
		return ExportSummary{}, err
	}
	summary.Files = append(summary.Files, "summary.md")
	summary.Bytes += int64(len(md))

	// Streamed, not marshaled whole: a 5000-job report is several megabytes of
	// JSON, and the export already writes through a staging file, so the encoder
	// can produce it in place. SetIndent plus Encode yields exactly the bytes
	// Report.JSON returns (indented object and a trailing newline).
	metaBytes, err := fsutil.WriteStreamAtomic(filepath.Join(tmp, "metadata.json"), func(w io.Writer) (int64, error) {
		counter := &fsutil.LastByteWriter{W: w}
		encoder := json.NewEncoder(counter)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(r); err != nil {
			return counter.N, err
		}
		return counter.N, nil
	})
	if err != nil {
		return ExportSummary{}, err
	}
	summary.Files = append(summary.Files, "metadata.json")
	summary.Bytes += metaBytes

	// Everything is in the staging directory: flush it so the rename publishes
	// complete entries, not just a complete directory.
	fsutil.SyncDir(jobsDir)
	fsutil.SyncDir(tmp)
	if err := commitDir(tmp, target); err != nil {
		return ExportSummary{}, err
	}
	committed = true
	return summary, nil
}

// writeFullLog streams job logs into the derived concatenation, in report
// order, without ever holding a whole log in memory.
func writeFullLog(path, jobsDir string, r *Report, written map[string]bool) (int64, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	bw := bufio.NewWriterSize(f, 1<<20)
	if _, err := io.WriteString(bw, "# rnv: derived concatenation of job logs.\n"+
		"# The authoritative, unmodified logs are the files under jobs/.\n"); err != nil {
		f.Close()
		return 0, err
	}
	// One buffer for the whole concatenation, and recycled: a 30-job export of
	// this derived file used to allocate a fresh 256 KiB buffer per job.
	vbuf := fsutil.GetBuffer()
	defer fsutil.PutBuffer(vbuf)
	for i := range r.Jobs {
		job := &r.Jobs[i]
		if !written[job.LogFile] {
			continue
		}
		if _, err := fmt.Fprintf(bw, "\n# ===== job: %s (id %d) conclusion=%s log=%s =====\n",
			oneLine(job.Name), job.ID, oneLine(job.Conclusion), oneLine(job.LogStatus)); err != nil {
			f.Close()
			return 0, err
		}
		src, err := os.Open(filepath.Join(jobsDir, filepath.Base(job.LogFile)))
		if err != nil {
			f.Close()
			return 0, err
		}
		tail := &fsutil.LastByteWriter{W: bw}
		n, copyErr := io.CopyBuffer(tail, src, vbuf)
		src.Close()
		if copyErr != nil {
			f.Close()
			return 0, copyErr
		}
		if n > 0 && tail.Last != '\n' {
			bw.WriteByte('\n')
		}
	}
	if err := bw.Flush(); err != nil {
		f.Close()
		return 0, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// commitDir moves the assembled report into place. When replacing, the old
// report is renamed aside first so the destination is never absent for longer
// than a single rename.
func commitDir(tmp, target string) error {
	if !fsutil.Exists(target) {
		if err := os.Rename(tmp, target); err != nil {
			return err
		}
		fsutil.SyncDir(filepath.Dir(target))
		return nil
	}
	old := fmt.Sprintf("%s.rnv-old-%d", target, time.Now().UnixNano())
	if err := os.Rename(target, old); err != nil {
		return fmt.Errorf("cannot replace %s: %w", target, err)
	}
	if err := os.Rename(tmp, target); err != nil {
		if restoreErr := os.Rename(old, target); restoreErr != nil {
			return fmt.Errorf("cannot move report into place: %w (previous report left at %s)", err, old)
		}
		return err
	}
	fsutil.SyncDir(filepath.Dir(target))
	_ = os.RemoveAll(old)
	return nil
}

// sweepStaleTempDirs removes abandoned export staging directories from a
// previous crash. Recent ones are left alone in case another process is live.
func sweepStaleTempDirs(parent string) {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, ".rnv-export-") && !strings.Contains(name, ".rnv-old-") {
			continue
		}
		if !e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(parent, name))
	}
}

// uniqueSlugs assigns a filesystem-safe, collision-free name per job.
//
// Generated suffixes are themselves probed against the used set, so an
// explicitly named job (for example "test-2") can never collide with a name
// synthesized for a duplicate ("test").
func uniqueSlugs(jobs []Job) map[int64]string {
	out := make(map[int64]string, len(jobs))
	used := make(map[string]struct{}, len(jobs))
	// next records the last suffix probed per base so repeated duplicates do
	// not rescan from 2 each time (which is O(n^2) for many same-named jobs).
	next := make(map[string]int, len(jobs))
	for _, j := range jobs {
		base := Slug(j.Name)
		if base == "" {
			base = fmt.Sprintf("job-%d", j.ID)
		}
		name := base
		if _, taken := used[name]; taken {
			// First duplicate becomes base-2, matching the historical scheme.
			if _, ok := next[base]; !ok {
				next[base] = 1
			}
			for {
				next[base]++
				candidate := suffixedName(base, next[base])
				if _, clash := used[candidate]; !clash {
					name = candidate
					break
				}
			}
		}
		used[name] = struct{}{}
		out[j.ID] = name
	}
	return out
}

// suffixedName appends "-<n>" to base without letting the result exceed the
// slug cap, so a long duplicate name cannot produce a file name that a
// cap-abiding filesystem or archive would reject. The suffix is what makes the
// name unique, so bytes are taken from the base rather than dropped from the
// suffix.
func suffixedName(base string, n int) string {
	suffix := "-" + strconv.Itoa(n)
	if len(base)+len(suffix) <= maxSlugBytes {
		return base + suffix
	}
	keep := maxSlugBytes - len(suffix)
	if keep < 0 {
		// Pathological: the suffix alone exceeds the cap. Keep the suffix, since
		// dropping it would guarantee a collision.
		return suffix[1:]
	}
	cut := base[:keep]
	for len(cut) > 0 {
		if r, size := utf8.DecodeLastRuneInString(cut); r != utf8.RuneError || size > 1 {
			break
		}
		cut = cut[:len(cut)-1]
	}
	cut = strings.TrimRight(cut, "-.")
	return cut + suffix
}

// Slug converts a job name into a safe file name.
func Slug(name string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		// Keep letters and digits from every script so non-ASCII job names stay
		// readable in exports instead of collapsing to job-<id>.
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '_':
			b.WriteRune(r)
			lastDash = false
		case r == '-':
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	s := strings.Trim(b.String(), "-.")
	if s == "" || s == "." || s == ".." {
		return ""
	}
	if len(s) > maxSlugBytes {
		s = s[:maxSlugBytes]
		// The cut can land inside a rune. DecodeLastRuneInString reports an
		// incomplete trailing sequence as RuneError with size 1, so dropping
		// those bytes (at most UTFMax-1 of them) restores valid UTF-8 without
		// ever indexing past the end of s. A genuine U+FFFD decodes with
		// size 3 and is preserved.
		for len(s) > 0 {
			if r, size := utf8.DecodeLastRuneInString(s); r != utf8.RuneError || size > 1 {
				break
			}
			s = s[:len(s)-1]
		}
		s = strings.TrimRight(s, "-.")
		if strings.Trim(s, ".") == "" {
			return ""
		}
	}
	// Windows reserves device names (CON, NUL, COM1, ...) with or without an
	// extension, so a job named "con" must not become jobs/con.log.
	if isReservedName(s) {
		s = "job-" + s
	}
	return s
}

const maxSlugBytes = 200

func isReservedName(s string) bool {
	base := s
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	switch base {
	case "con", "prn", "aux", "nul":
		return true
	}
	if len(base) == 4 && (strings.HasPrefix(base, "com") || strings.HasPrefix(base, "lpt")) {
		return base[3] >= '1' && base[3] <= '9'
	}
	return false
}
