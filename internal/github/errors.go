package github

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// ErrorKind classifies an API failure so the CLI can map it to an exit code.
type ErrorKind int

const (
	// KindAPI is an unexpected API response.
	KindAPI ErrorKind = iota
	// KindAuth is an authentication or authorization failure.
	KindAuth
	// KindNotFound means the requested object or log is unavailable.
	KindNotFound
	// KindRateLimit means GitHub rate limited the request.
	KindRateLimit
	// KindNetwork is a transport-level failure.
	KindNetwork
	// KindBadResponse is a malformed response body.
	KindBadResponse
)

func (k ErrorKind) String() string {
	switch k {
	case KindAuth:
		return "authentication"
	case KindNotFound:
		return "not found"
	case KindRateLimit:
		return "rate limited"
	case KindNetwork:
		return "network"
	case KindBadResponse:
		return "bad response"
	default:
		return "API"
	}
}

// Error is a typed GitHub API error. It never contains the access token.
type Error struct {
	Kind       ErrorKind
	StatusCode int
	Message    string
	RetryAfter time.Duration
	// Hint is an actionable next step for the user.
	Hint string
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString(e.Kind.String())
	if e.StatusCode != 0 {
		fmt.Fprintf(&b, " (HTTP %d)", e.StatusCode)
	}
	if e.Message != "" {
		b.WriteString(": ")
		b.WriteString(e.Message)
	}
	if e.Hint != "" {
		b.WriteString(" — ")
		b.WriteString(e.Hint)
	}
	return b.String()
}

// IsKind reports whether err (or any wrapped error) is a GitHub Error of kind k.
func IsKind(err error, k ErrorKind) bool {
	var ge *Error
	if errors.As(err, &ge) {
		return ge.Kind == k
	}
	return false
}

func messageFromBody(body []byte, fallback string) string {
	msg := strings.TrimSpace(string(body))
	msg = strings.Join(strings.Fields(msg), " ")
	if msg == "" {
		return fallback
	}
	const max = 300
	if len(msg) > max {
		msg = msg[:max] + "…"
	}
	return msg
}

func authHint(token string) string {
	if token == "" {
		return "no GitHub token found; set GH_TOKEN or GITHUB_TOKEN with repo scope"
	}
	return "the configured token lacks permission for this repository or has expired; check GH_TOKEN/GITHUB_TOKEN"
}

func rateLimitWait(hdr interface{ Get(string) string }, now time.Time) (time.Duration, bool) {
	remaining := hdr.Get("X-RateLimit-Remaining")
	retryAfter := hdr.Get("Retry-After")
	if retryAfter != "" {
		if d, err := parseRetryAfter(retryAfter, now); err == nil {
			return d, true
		}
	}
	if remaining == "0" {
		if reset := hdr.Get("X-RateLimit-Reset"); reset != "" {
			if t, err := parseUnix(reset); err == nil {
				d := t.Sub(now)
				if d < 0 {
					d = 0
				}
				return d, true
			}
		}
		return time.Minute, true
	}
	return 0, false
}

func parseRetryAfter(v string, now time.Time) (time.Duration, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, fmt.Errorf("empty Retry-After")
	}
	if secs, err := parseUnix(v); err == nil {
		d := secs.Sub(now)
		// A bare number is a delay in seconds; a value large enough to look like
		// an absolute epoch is treated as an absolute timestamp.
		if secs.Year() < 2000 {
			d = time.Duration(secs.Unix()) * time.Second
		}
		if d < 0 {
			d = 0
		}
		return d, nil
	}
	if t, err := http.ParseTime(v); err == nil {
		d := t.Sub(now)
		if d < 0 {
			d = 0
		}
		return d, nil
	}
	return 0, fmt.Errorf("unparseable Retry-After %q", v)
}

func parseUnix(v string) (time.Time, error) {
	var secs int64
	_, err := fmt.Sscanf(strings.TrimSpace(v), "%d", &secs)
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(secs, 0), nil
}
