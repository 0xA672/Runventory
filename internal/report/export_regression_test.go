package report

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func okReader(content string) func(int64) (io.ReadCloser, error) {
	return func(int64) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(content)), nil
	}
}

// A log that cannot be read during export must not leave a dangling log_file
// reference in metadata.json, which is the "complete export" marker.
func TestExportReadFailureScrubsMetadata(t *testing.T) {
	rep := buildFixture(t)
	target := filepath.Join(t.TempDir(), "out")
	sum, err := Write(rep, ExportOptions{
		Dir: target,
		Read: func(jobID int64) (io.ReadCloser, error) {
			if jobID == 11 {
				return nil, errors.New("cache entry evicted")
			}
			return io.NopCloser(strings.NewReader("linux ok\n")), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Jobs != 1 {
		t.Fatalf("exported jobs = %d", sum.Jobs)
	}
	if len(sum.Unavailable) != 1 || !strings.Contains(sum.Unavailable[0], "test-windows") {
		t.Fatalf("unavailable = %#v", sum.Unavailable)
	}
	if rep.Jobs[1].LogFile != "" {
		t.Fatalf("log_file not scrubbed: %q", rep.Jobs[1].LogFile)
	}
	if len(rep.Jobs[1].Findings) > 0 && rep.Jobs[1].Findings[0].Source != "" {
		t.Fatalf("finding source not scrubbed: %q", rep.Jobs[1].Findings[0].Source)
	}
	meta, err := os.ReadFile(filepath.Join(target, "metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Jobs []struct {
			Name    string `json:"name"`
			LogFile string `json:"log_file"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(meta, &doc); err != nil {
		t.Fatal(err)
	}
	for _, j := range doc.Jobs {
		if j.Name == "test-windows" && j.LogFile != "" {
			t.Fatalf("metadata advertises an unwritten log: %q", j.LogFile)
		}
		if j.LogFile != "" {
			if _, err := os.Stat(filepath.Join(target, filepath.FromSlash(j.LogFile))); err != nil {
				t.Fatalf("metadata log_file %q does not exist: %v", j.LogFile, err)
			}
		}
	}
	md, err := os.ReadFile(filepath.Join(target, "summary.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(md), "jobs/test-windows.log") {
		t.Fatalf("summary.md references a log that was not written:\n%s", md)
	}
}

func TestExportRefusesDangerousTargets(t *testing.T) {
	rep := buildFixture(t)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	targets := []string{".", "..", filepath.Dir(cwd), string(filepath.Separator)}
	for _, target := range targets {
		if _, err := Write(rep, ExportOptions{Dir: target, Force: true, Read: okReader("x\n")}); err == nil {
			t.Fatalf("target %q was accepted", target)
		} else if !strings.Contains(err.Error(), "refusing") {
			t.Fatalf("target %q: unexpected error %v", target, err)
		}
	}
	// A protected path (the cache directory) must also be refused.
	protected := t.TempDir()
	if _, err := Write(rep, ExportOptions{
		Dir:       filepath.Join(protected, "out"),
		Force:     true,
		Protected: []string{filepath.Join(protected, "out")},
		Read:      okReader("x\n"),
	}); err == nil {
		t.Fatal("protected target was accepted")
	}
	if _, err := os.Stat(protected); err != nil {
		t.Fatalf("protected directory was removed: %v", err)
	}
}

func TestExportSingleJobCreatesParentDirectory(t *testing.T) {
	rep := buildFixture(t)
	target := filepath.Join(t.TempDir(), "nested", "deeper", "windows.log")
	sum, err := Write(rep, ExportOptions{
		Dir:         target,
		SingleJobID: 11,
		Read:        okReader("raw\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sum.Single || sum.Bytes != 4 {
		t.Fatalf("summary = %#v", sum)
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "raw\n" {
		t.Fatalf("content = %q err %v", data, err)
	}
}

func TestForceExportReplacesCleanly(t *testing.T) {
	parent := t.TempDir()
	target := filepath.Join(parent, "ci-report")
	if _, err := Write(buildFixture(t), ExportOptions{Dir: target, Read: okReader("old\n")}); err != nil {
		t.Fatal(err)
	}
	if _, err := Write(buildFixture(t), ExportOptions{Dir: target, Force: true, Read: okReader("new\n")}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(target, "jobs", "test-windows.log"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "new\n" {
		t.Fatalf("content after force export = %q", data)
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".rnv-old-") || strings.HasPrefix(e.Name(), ".rnv-export-") {
			t.Fatalf("leftover staging directory %s", e.Name())
		}
	}
}

func TestExportWorkersClamps(t *testing.T) {
	cases := []struct {
		given, want int
	}{
		{0, defaultExportConcurrency},
		{-3, defaultExportConcurrency},
		{1, 1},
		{4, 4},
		{maxExportConcurrency, maxExportConcurrency},
		{maxExportConcurrency + 100, maxExportConcurrency},
	}
	for _, tc := range cases {
		if got := (ExportOptions{Concurrency: tc.given}).workers(); got != tc.want {
			t.Fatalf("workers(%d) = %d, want %d", tc.given, got, tc.want)
		}
	}
}

// The parsed --concurrency must reach the exporter: it used to be a hardcoded
// constant, so the flag changed nothing.
func TestExportHonoursConcurrency(t *testing.T) {
	var inFlight, peak int32
	record := func() {
		n := atomic.AddInt32(&inFlight, 1)
		for {
			p := atomic.LoadInt32(&peak)
			if n <= p || atomic.CompareAndSwapInt32(&peak, p, n) {
				return
			}
		}
	}
	reader := func(int64) (io.ReadCloser, error) {
		record()
		// Hold the slot long enough for an unbounded exporter to overlap.
		time.Sleep(15 * time.Millisecond)
		atomic.AddInt32(&inFlight, -1)
		return io.NopCloser(strings.NewReader("log line\n")), nil
	}
	if _, err := Write(buildFixture(t), ExportOptions{
		Dir:         filepath.Join(t.TempDir(), "out"),
		Concurrency: 1,
		Read:        reader,
	}); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&peak); got != 1 {
		t.Fatalf("peak concurrent reads = %d, want 1", got)
	}
}

// metadata.json is streamed through an encoder rather than marshaled whole, so
// the on-disk bytes must stay exactly what Report.JSON produces.
func TestExportMetadataMatchesJSON(t *testing.T) {
	rep := buildFixture(t)
	target := filepath.Join(t.TempDir(), "out")
	if _, err := Write(rep, ExportOptions{Dir: target, Read: okReader("windows\n")}); err != nil {
		t.Fatal(err)
	}
	want, err := rep.JSON()
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(target, "metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("metadata.json drifted from Report.JSON:\nwant %s\ngot  %s", want, got)
	}
}

func TestExportMetadataNeverReferencesMissingFiles(t *testing.T) {
	// Every log_file present in metadata must exist on disk, including after a
	// partially failed export.
	rep := buildFixture(t)
	target := filepath.Join(t.TempDir(), "out")
	if _, err := Write(rep, ExportOptions{
		Dir: target,
		Read: func(jobID int64) (io.ReadCloser, error) {
			if jobID == 10 {
				return nil, errors.New("gone")
			}
			return io.NopCloser(strings.NewReader("windows\n")), nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	meta, err := os.ReadFile(filepath.Join(target, "metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Jobs []struct {
			LogFile string `json:"log_file"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(meta, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Jobs) != 2 {
		t.Fatalf("jobs = %d", len(doc.Jobs))
	}
	for _, j := range doc.Jobs {
		if j.LogFile == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(target, filepath.FromSlash(j.LogFile))); err != nil {
			t.Fatalf("metadata references %q which is missing: %v", j.LogFile, err)
		}
	}
}
