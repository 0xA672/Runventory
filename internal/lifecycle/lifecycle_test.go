package lifecycle

import "testing"

func TestStatusComplete(t *testing.T) {
	tests := []struct {
		s    Status
		want bool
	}{
		{StatusCompleted, true},
		{StatusInProgress, false},
		{StatusQueued, false},
		{"", false},
		{"unknown_future_status", false},
	}
	for _, tt := range tests {
		if got := tt.s.Complete(); got != tt.want {
			t.Errorf("Status(%q).Complete() = %v, want %v", tt.s, got, tt.want)
		}
	}
}

func TestStatusRunning(t *testing.T) {
	if !StatusInProgress.Running() {
		t.Error("in_progress should be Running")
	}
	if StatusCompleted.Running() {
		t.Error("completed should not be Running")
	}
}

func TestStatusPending(t *testing.T) {
	pending := []Status{StatusQueued, StatusWaiting, StatusPending, StatusRequested, ""}
	for _, s := range pending {
		if !s.Pending() {
			t.Errorf("Status(%q) should be Pending", s)
		}
	}
	notPending := []Status{StatusInProgress, StatusCompleted}
	for _, s := range notPending {
		if s.Pending() {
			t.Errorf("Status(%q) should not be Pending", s)
		}
	}
}

func TestConclusionFailed(t *testing.T) {
	failed := []Conclusion{ConclusionFailure, ConclusionTimedOut, ConclusionStartupFailure}
	for _, c := range failed {
		if !c.Failed() {
			t.Errorf("Conclusion(%q) should be Failed", c)
		}
	}
	notFailed := []Conclusion{ConclusionSuccess, ConclusionCancelled, ConclusionSkipped, ConclusionNeutral, ConclusionActionRequired, "", "unknown"}
	for _, c := range notFailed {
		if c.Failed() {
			t.Errorf("Conclusion(%q) should not be Failed", c)
		}
	}
}

func TestConclusionSucceeded(t *testing.T) {
	succeeded := []Conclusion{ConclusionSuccess, ConclusionSkipped, ConclusionNeutral}
	for _, c := range succeeded {
		if !c.Succeeded() {
			t.Errorf("Conclusion(%q) should be Succeeded", c)
		}
	}
	notSucceeded := []Conclusion{ConclusionFailure, ConclusionTimedOut, ConclusionCancelled, ConclusionActionRequired, ConclusionStartupFailure, ""}
	for _, c := range notSucceeded {
		if c.Succeeded() {
			t.Errorf("Conclusion(%q) should not be Succeeded", c)
		}
	}
}

func TestConclusionDone(t *testing.T) {
	if !ConclusionSuccess.Done() {
		t.Error("success should be Done")
	}
	if Conclusion("").Done() {
		t.Error("empty conclusion should not be Done")
	}
}

func TestConclusionLabel(t *testing.T) {
	tests := []struct {
		c    Conclusion
		want string
	}{
		{ConclusionSuccess, "PASS"},
		{ConclusionFailure, "FAIL"},
		{ConclusionTimedOut, "FAIL"},
		{ConclusionStartupFailure, "FAIL"},
		{ConclusionCancelled, "CANCEL"},
		{ConclusionSkipped, "SKIP"},
		{ConclusionNeutral, "NEUTRAL"},
		{ConclusionActionRequired, "ACTION"},
		{"", "UNKNOWN"},
		{"unknown_future", "UNKNOWN"},
	}
	for _, tt := range tests {
		if got := tt.c.Label(); got != tt.want {
			t.Errorf("Conclusion(%q).Label() = %q, want %q", tt.c, got, tt.want)
		}
	}
}

func TestStatusLabel(t *testing.T) {
	tests := []struct {
		s    Status
		want string
	}{
		{StatusInProgress, "RUN"},
		{StatusQueued, "QUEUE"},
		{StatusWaiting, "QUEUE"},
		{StatusPending, "QUEUE"},
		{StatusRequested, "QUEUE"},
		{StatusCompleted, "DONE"},
		{"", "UNKNOWN"},
		{"unknown", "UNKNOWN"},
	}
	for _, tt := range tests {
		if got := tt.s.Label(); got != tt.want {
			t.Errorf("Status(%q).Label() = %q, want %q", tt.s, got, tt.want)
		}
	}
}

func TestConclusionLabelFromPair(t *testing.T) {
	// A completed entity uses its conclusion.
	if got := ConclusionLabel(ConclusionFailure, StatusCompleted); got != "FAIL" {
		t.Errorf("got %q, want FAIL", got)
	}
	// An incomplete entity uses its status.
	if got := ConclusionLabel("", StatusInProgress); got != "RUN" {
		t.Errorf("got %q, want RUN", got)
	}
	if got := ConclusionLabel("", StatusQueued); got != "QUEUE" {
		t.Errorf("got %q, want QUEUE", got)
	}
}

// TestWireValuesMatchGitHub ensures the constants match the API wire format
// exactly. A typo here would silently break every comparison.
func TestWireValuesMatchGitHub(t *testing.T) {
	statuses := map[Status]string{
		StatusQueued:     "queued",
		StatusInProgress: "in_progress",
		StatusCompleted:  "completed",
		StatusWaiting:    "waiting",
		StatusPending:    "pending",
		StatusRequested:  "requested",
	}
	for k, v := range statuses {
		if string(k) != v {
			t.Errorf("Status %v = %q, want %q", k, string(k), v)
		}
	}
	conclusions := map[Conclusion]string{
		ConclusionSuccess:        "success",
		ConclusionFailure:        "failure",
		ConclusionTimedOut:       "timed_out",
		ConclusionCancelled:      "cancelled",
		ConclusionSkipped:        "skipped",
		ConclusionNeutral:        "neutral",
		ConclusionActionRequired: "action_required",
		ConclusionStartupFailure: "startup_failure",
	}
	for k, v := range conclusions {
		if string(k) != v {
			t.Errorf("Conclusion %v = %q, want %q", k, string(k), v)
		}
	}
}
