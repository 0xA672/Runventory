package discovery

import (
	"errors"
	"testing"
	"time"

	"github.com/0xA672/rnv/internal/github"
	"github.com/0xA672/rnv/internal/lifecycle"
)

func run(id int64, sha, branch, event, workflow, conclusion string, created time.Time) github.Run {
	return github.Run{
		ID: id, RunNumber: id, Attempt: 1, WorkflowID: 7, Name: workflow,
		Path:    ".github/workflows/" + workflow + ".yml",
		HeadSHA: sha, HeadBranch: branch, Event: event,
		Status: lifecycle.StatusCompleted, Conclusion: lifecycle.Conclusion(conclusion), CreatedAt: created,
	}
}

func TestSelectRunLatest(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	runs := []github.Run{
		run(1, "aaaaaaa1", "main", "push", "ci", "success", base),
		run(2, "aaaaaaa2", "main", "push", "ci", "failure", base.Add(time.Hour)),
		run(3, "aaaaaaa3", "main", "push", "ci", "success", base.Add(2*time.Hour)),
	}
	sel, err := SelectRun(runs, SelectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if sel.Run.ID != 3 {
		t.Fatalf("selected %d, want 3", sel.Run.ID)
	}
	if sel.Candidates == nil {
		t.Fatal("expected candidates")
	}
}

func TestSelectRunFilters(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	runs := []github.Run{
		run(1, "aaaaaaaa1111", "main", "push", "ci", "success", base),
		run(2, "bbbbbbbb2222", "main", "push", "ci", "failure", base.Add(time.Hour)),
		run(3, "cccccccc3333", "feature/x", "pull_request", "lint", "success", base.Add(2*time.Hour)),
	}

	sel, err := SelectRun(runs, SelectOptions{Commit: "bbbbbbbb2222"})
	if err != nil || sel.Run.ID != 2 {
		t.Fatalf("commit filter: got %d err %v", sel.Run.ID, err)
	}
	// Short SHA is accepted when it prefixes the full hash.
	sel, err = SelectRun(runs, SelectOptions{Commit: "ccccccc"})
	if err != nil || sel.Run.ID != 3 {
		t.Fatalf("short commit filter: got %d err %v", sel.Run.ID, err)
	}
	sel, err = SelectRun(runs, SelectOptions{Failed: true})
	if err != nil || sel.Run.ID != 2 {
		t.Fatalf("failed filter: got %d err %v", sel.Run.ID, err)
	}
	sel, err = SelectRun(runs, SelectOptions{Branch: "feature/x"})
	if err != nil || sel.Run.ID != 3 {
		t.Fatalf("branch filter: got %d err %v", sel.Run.ID, err)
	}
	sel, err = SelectRun(runs, SelectOptions{Event: "pull_request"})
	if err != nil || sel.Run.ID != 3 {
		t.Fatalf("event filter: got %d err %v", sel.Run.ID, err)
	}
	sel, err = SelectRun(runs, SelectOptions{Workflow: "lint.yml"})
	if err != nil || sel.Run.ID != 3 {
		t.Fatalf("workflow file filter: got %d err %v", sel.Run.ID, err)
	}
	sel, err = SelectRun(runs, SelectOptions{Workflow: "ci"})
	if err != nil || sel.Run.ID != 2 {
		t.Fatalf("workflow name filter: got %d err %v", sel.Run.ID, err)
	}
}

func TestSelectRunNoSubstitution(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	runs := []github.Run{run(1, "aaaaaaaa1111", "main", "push", "ci", "success", base)}
	_, err := SelectRun(runs, SelectOptions{Commit: "deadbeefdeadbeef"})
	if !errors.Is(err, ErrNoMatchingRun) {
		t.Fatalf("err = %v, want ErrNoMatchingRun", err)
	}
	var nre *NoRunError
	if !errors.As(err, &nre) || nre.Commit == "" {
		t.Fatalf("expected NoRunError with commit, got %#v", err)
	}
}

func TestSelectRunAmbiguous(t *testing.T) {
	same := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	runs := []github.Run{
		run(10, "abcdef123456", "main", "push", "ci", "success", same),
		run(11, "abcdef123456", "main", "push", "deploy", "success", same),
	}
	_, err := SelectRun(runs, SelectOptions{Commit: "abcdef123456"})
	if !errors.Is(err, ErrAmbiguousRun) {
		t.Fatalf("err = %v, want ErrAmbiguousRun", err)
	}
	var are *AmbiguousRunError
	if !errors.As(err, &are) || len(are.Candidates) != 2 {
		t.Fatalf("expected 2 candidates, got %#v", err)
	}
}

func TestSelectJobs(t *testing.T) {
	jobs := []github.Job{
		{ID: 1, Name: "test-linux", Conclusion: "success"},
		{ID: 2, Name: "test-windows", Conclusion: "failure"},
		{ID: 3, Name: "deploy", Conclusion: "skipped"},
	}
	got, err := SelectJobs(jobs, JobFilter{Name: "test-windows"})
	if err != nil || len(got) != 1 || got[0].ID != 2 {
		t.Fatalf("by name: got %v err %v", got, err)
	}
	got, err = SelectJobs(jobs, JobFilter{Name: "2"})
	if err != nil || len(got) != 1 || got[0].Name != "test-windows" {
		t.Fatalf("by id: got %v err %v", got, err)
	}
	got, err = SelectJobs(jobs, JobFilter{FailedOnly: true})
	if err != nil || len(got) != 1 || got[0].ID != 2 {
		t.Fatalf("failed only: got %v err %v", got, err)
	}
	if _, err = SelectJobs(jobs, JobFilter{Name: "nope"}); !errors.Is(err, ErrNoMatchingJob) {
		t.Fatalf("missing job err = %v", err)
	}
	dup := append(jobs, github.Job{ID: 4, Name: "test-linux", Conclusion: "success"})
	var amb *AmbiguousJobError
	if _, err = SelectJobs(dup, JobFilter{Name: "test-linux"}); !errors.As(err, &amb) {
		t.Fatalf("expected ambiguity, got %v", err)
	}
	if _, err = SelectJobs(jobs, JobFilter{Name: "DEPLOY"}); err != nil {
		t.Fatalf("case-insensitive match failed: %v", err)
	}
}
