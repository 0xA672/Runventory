// Package textsafe sanitizes user-authored strings for single-line output.
//
// Job names come from repository workflow YAML, so they can carry newlines,
// ANSI escapes or fake section markers. Every place that writes such a value
// into a captured stream — report artifacts, log headers, `job:line:` prefixes,
// progress notes — must sanitize it the same way, or one such value can forge a
// header or a match line in a merged 2>&1 transcript.
//
// It is a leaf package on purpose: both report and retrieval need it, and
// retrieval cannot import report.
package textsafe

import (
	"strings"
	"unicode/utf8"
)

// StripControl replaces newlines and tabs with spaces and drops other C0/C1
// control characters.
func StripControl(s string) string {
	var b strings.Builder
	changed := false
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			b.WriteByte(' ')
			changed = true
		case r < 0x20 || (r >= 0x7f && r < 0xa0):
			changed = true
		default:
			b.WriteRune(r)
		}
	}
	if !changed {
		return s
	}
	return b.String()
}

// OneLine makes a user-authored value safe for a single-line output field:
// control characters are neutralized, runs of whitespace collapse to one space,
// and the result is capped so an absurd name cannot dominate a line.
func OneLine(s string) string {
	s = strings.Join(strings.Fields(StripControl(s)), " ")
	const max = 200
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max]) + "…"
}
