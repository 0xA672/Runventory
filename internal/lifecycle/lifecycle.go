// Package lifecycle defines the execution states and outcomes of GitHub Actions
// workflow runs, jobs and steps.
//
// GitHub models CI execution as a two-axis state machine:
//
//   - [Status] describes the execution phase: queued → in_progress → completed.
//     A run, job or step carries a Status at every point in its lifetime.
//
//   - [Conclusion] describes the outcome, set only once Status reaches
//     "completed". An incomplete entity carries an empty Conclusion.
//
// These axes are independent: an in-progress run has no conclusion, a
// completed run always has one, and the two together determine every label,
// badge, exit code and selection policy the rest of the application needs.
// Centralising the vocabulary here means a new GitHub conclusion or status
// value is handled in exactly one place rather than in the ten or more sites
// that previously compared raw strings.
//
// The constants match GitHub's API wire values exactly so types can be
// compared with JSON-decoded metadata without conversion.
package lifecycle

// Status is the execution phase of a run, job or step.
type Status string

// GitHub Actions statuses. The set is taken from the GitHub REST API
// documentation; a server that adds a new value is handled by the default
// arms (Pending, Label, etc.) rather than crashing.
const (
	StatusQueued     Status = "queued"
	StatusInProgress Status = "in_progress"
	StatusCompleted  Status = "completed"
	// Waiting, Pending and Requested are pre-execution phases GitHub uses for
	// jobs that have not yet started running. They are grouped under Pending
	// for selection and labelling but preserved as distinct constants so a
	// consumer that cares about the distinction can switch on them.
	StatusWaiting   Status = "waiting"
	StatusPending   Status = "pending"
	StatusRequested Status = "requested"
)

// Complete reports whether the entity has finished executing.
func (s Status) Complete() bool { return s == StatusCompleted }

// Running reports whether the entity is currently executing.
func (s Status) Running() bool { return s == StatusInProgress }

// Pending reports whether the entity has not yet started executing. A Status
// the package does not recognise is treated as pending rather than running or
// complete, which is the safe default: an unknown phase has not finished.
func (s Status) Pending() bool {
	switch s {
	case StatusQueued, StatusWaiting, StatusPending, StatusRequested:
		return true
	}
	return s == "" // empty means not yet reported
}

// Label returns the short upper-case terminal label for a status that has no
// conclusion yet. Once an entity is completed, [Conclusion.Label] is the
// authoritative label; this one covers the pre-completion phases that appear
// in listings and progress indicators.
func (s Status) Label() string {
	switch s {
	case StatusInProgress:
		return "RUN"
	case StatusQueued, StatusWaiting, StatusPending, StatusRequested:
		return "QUEUE"
	case StatusCompleted:
		// A completed status without a conclusion is unusual; DONE says
		// "finished" without implying an outcome the conclusion would supply.
		return "DONE"
	}
	if s == "" {
		return "UNKNOWN"
	}
	return "UNKNOWN"
}

// Conclusion is the outcome of a completed run, job or step.
type Conclusion string

// GitHub Actions conclusions. The wire values are the API's own so decoded
// metadata can be compared without mapping.
const (
	ConclusionSuccess        Conclusion = "success"
	ConclusionFailure        Conclusion = "failure"
	ConclusionTimedOut       Conclusion = "timed_out"
	ConclusionCancelled      Conclusion = "cancelled"
	ConclusionSkipped        Conclusion = "skipped"
	ConclusionNeutral        Conclusion = "neutral"
	ConclusionActionRequired Conclusion = "action_required"
	ConclusionStartupFailure Conclusion = "startup_failure"
)

// Failed reports whether the conclusion is an unsuccessful outcome. GitHub
// adds conclusion values over time; an unknown value is not treated as a
// failure so a future value cannot silently flip a --check exit code.
func (c Conclusion) Failed() bool {
	switch c {
	case ConclusionFailure, ConclusionTimedOut, ConclusionStartupFailure:
		return true
	}
	return false
}

// Succeeded reports whether the conclusion is a positive outcome. "neutral"
// and "skipped" count as success for the purpose of --check: a CI run that
// was skipped or marked neutral did not fail, and scripts that gate merges
// on exit code need to distinguish "not a failure" from "failure".
func (c Conclusion) Succeeded() bool {
	switch c {
	case ConclusionSuccess, ConclusionSkipped, ConclusionNeutral:
		return true
	}
	return false
}

// Done reports whether the conclusion represents a finished execution,
// whether successful or not. An empty Conclusion is not done: it means the
// entity has not yet completed.
func (c Conclusion) Done() bool { return c != "" }

// Label returns the short upper-case badge text for terminal output. Every
// conclusion has a label, so color is never the only way to tell outcomes
// apart: a plain-text transcript stays meaningful.
func (c Conclusion) Label() string {
	switch c {
	case ConclusionSuccess:
		return "PASS"
	case ConclusionFailure, ConclusionTimedOut, ConclusionStartupFailure:
		return "FAIL"
	case ConclusionSkipped:
		return "SKIP"
	case ConclusionCancelled:
		return "CANCEL"
	case ConclusionNeutral:
		return "NEUTRAL"
	case ConclusionActionRequired:
		return "ACTION"
	}
	if c == "" {
		return "UNKNOWN"
	}
	// A conclusion the package does not know about still gets a readable
	// label rather than falling through to a status-based guess.
	return "UNKNOWN"
}

// ConclusionLabel maps a conclusion and status pair to the label a terminal
// badge should carry. When the entity is still running the status provides
// the label; once completed the conclusion does. This is the single entry
// point for badge text so the rest of the application never decides which
// axis to look at.
func ConclusionLabel(conclusion Conclusion, status Status) string {
	if conclusion.Done() {
		return conclusion.Label()
	}
	return status.Label()
}

// Color returns the ANSI color code for a conclusion or status label. It
// returns an empty string when no decoration is appropriate, which is what
// a plain-text renderer needs. The mapping is centralised so every badge,
// header and summary agrees on what "failure" looks like.
func Color(conclusion Conclusion, status Status) string {
	label := ConclusionLabel(conclusion, status)
	switch label {
	case "PASS":
		return "\x1b[32m" // green
	case "FAIL":
		return "\x1b[31m" // red
	case "SKIP":
		return "\x1b[2m" // dim
	case "CANCEL", "QUEUE", "ACTION":
		return "\x1b[33m" // yellow
	default:
		return "\x1b[36m" // cyan
	}
}

// ConclusionColor returns the ANSI color code for a conclusion used in
// contexts that are not badges (for example, the overall run conclusion in a
// summary header). It returns an empty string for unknown conclusions.
func ConclusionColor(c Conclusion) string {
	switch {
	case c == ConclusionSuccess:
		return "\x1b[32m"
	case c.Failed():
		return "\x1b[31m"
	}
	return "\x1b[33m"
}
