package report

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/runventory/rnv/internal/fsutil"
)

// ErrExportExists means the export target already exists and Force was not set.
var ErrExportExists = errors.New("export target already exists")

// ExportOptions controls report export.
type ExportOptions struct {
	// Dir is the target directory, or the target file for a single job export.
	Dir string
	// Force replaces an existing target.
	Force bool
	// Read returns the raw log bytes for a job ID.
	Read func(jobID int64) ([]byte, error)
	// SingleJobID, when non-zero, exports only that job as a raw log file.
	SingleJobID int64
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
	if fsutil.Exists(target) && !opt.Force {
		return ExportSummary{}, fmt.Errorf("%w: %s (use --force to overwrite)", ErrExportExists, target)
	}
	data, err := opt.Read(job.ID)
	if err != nil {
		return ExportSummary{}, fmt.Errorf("read log for %s: %w", job.Name, err)
	}
	if err := fsutil.WriteFileAtomic(target, data); err != nil {
		return ExportSummary{}, err
	}
	return ExportSummary{
		Path:   target,
		Single: true,
		Files:  []string{filepath.Base(target)},
		Bytes:  int64(len(data)),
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
		case "missing", "failed", "not-retrieved", "":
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
	if fsutil.Exists(target) {
		if !opt.Force {
			return ExportSummary{}, fmt.Errorf("%w: %s (use --force to overwrite)", ErrExportExists, target)
		}
	}
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return ExportSummary{}, err
	}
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
	if err := os.MkdirAll(jobsDir, 0o755); err != nil {
		return ExportSummary{}, err
	}

	summary := ExportSummary{Path: target}
	var fullLog strings.Builder
	fullLog.WriteString("# rnv: derived concatenation of job logs.\n")
	fullLog.WriteString("# The authoritative, unmodified logs are the files under jobs/.\n")

	for i := range r.Jobs {
		job := &r.Jobs[i]
		if job.LogFile == "" {
			summary.Unavailable = append(summary.Unavailable, job.Name+": "+orDash(job.LogReason))
			continue
		}
		data, err := opt.Read(job.ID)
		if err != nil {
			summary.Unavailable = append(summary.Unavailable, job.Name+": "+err.Error())
			continue
		}
		name := filepath.Base(job.LogFile)
		rel := job.LogFile
		if err := fsutil.WriteFileAtomic(filepath.Join(jobsDir, name), data); err != nil {
			return ExportSummary{}, err
		}
		summary.Files = append(summary.Files, rel)
		summary.Bytes += int64(len(data))
		summary.Jobs++

		fmt.Fprintf(&fullLog, "\n# ===== job: %s (id %d) conclusion=%s log=%s =====\n",
			job.Name, job.ID, job.Conclusion, job.LogStatus)
		fullLog.Write(data)
		if len(data) > 0 && data[len(data)-1] != '\n' {
			fullLog.WriteByte('\n')
		}
	}

	if err := fsutil.WriteFileAtomic(filepath.Join(tmp, "full.log"), []byte(fullLog.String())); err != nil {
		return ExportSummary{}, err
	}
	summary.Files = append(summary.Files, "full.log")
	summary.Bytes += int64(fullLog.Len())

	md := []byte(r.Markdown())
	if err := fsutil.WriteFileAtomic(filepath.Join(tmp, "summary.md"), md); err != nil {
		return ExportSummary{}, err
	}
	summary.Files = append(summary.Files, "summary.md")
	summary.Bytes += int64(len(md))

	// metadata.json is written last: its presence marks a complete export.
	meta, err := r.JSON()
	if err != nil {
		return ExportSummary{}, err
	}
	if err := fsutil.WriteFileAtomic(filepath.Join(tmp, "metadata.json"), meta); err != nil {
		return ExportSummary{}, err
	}
	summary.Files = append(summary.Files, "metadata.json")
	summary.Bytes += int64(len(meta))

	if fsutil.Exists(target) {
		if !opt.Force {
			return ExportSummary{}, fmt.Errorf("%w: %s", ErrExportExists, target)
		}
		if err := os.RemoveAll(target); err != nil {
			return ExportSummary{}, err
		}
	}
	if err := os.Rename(tmp, target); err != nil {
		return ExportSummary{}, err
	}
	committed = true
	return summary, nil
}

// uniqueSlugs assigns a filesystem-safe, collision-free name per job.
func uniqueSlugs(jobs []Job) map[int64]string {
	out := make(map[int64]string, len(jobs))
	used := make(map[string]int, len(jobs))
	for _, j := range jobs {
		base := Slug(j.Name)
		if base == "" {
			base = fmt.Sprintf("job-%d", j.ID)
		}
		name := base
		if n, taken := used[name]; taken {
			n++
			used[name] = n
			name = fmt.Sprintf("%s-%d", base, n)
		} else {
			used[name] = 1
		}
		out[j.ID] = name
	}
	return out
}

// Slug converts a job name into a safe file name.
func Slug(name string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_':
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
	return s
}
