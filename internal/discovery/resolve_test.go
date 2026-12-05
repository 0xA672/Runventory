package discovery

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/0xA672/rnv/internal/github"
)

type fakeRunCache struct {
	run   github.Run
	etag  string
	ok    bool
	saved string
}

func (f *fakeRunCache) LoadRunWithETag(github.Repo, int64, int) (github.Run, string, bool, error) {
	return f.run, f.etag, f.ok, nil
}

func (f *fakeRunCache) SaveRunWithETag(_ github.Repo, _ github.Run, etag string) error {
	f.saved = etag
	return nil
}

func newClientFor(t *testing.T, url string) *github.Client {
	t.Helper()
	c := github.NewClient("")
	c.BaseURL = url
	return c
}

// A cached ETag must turn an explicit run re-fetch into a 304 that reuses the
// cached metadata instead of downloading it again.
func TestGetRunUsesCachedETag(t *testing.T) {
	var requests int
	var lastINM string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		lastINM = r.Header.Get("If-None-Match")
		if lastINM == `"v7"` {
			w.Header().Set("ETag", `"v7"`)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"v7"`)
		io.WriteString(w, `{"id":42,"attempt":1,"status":"completed","conclusion":"success","head_sha":"abc"}`)
	}))
	defer srv.Close()

	cached := github.Run{ID: 42, Attempt: 1, Status: "completed", Conclusion: "success", HeadSHA: "abc"}
	store := &fakeRunCache{run: cached, etag: `"v7"`, ok: true}

	run, err := getRun(context.Background(), newClientFor(t, srv.URL), store, github.Repo{Owner: "o", Name: "r"}, 42, 1)
	if err != nil {
		t.Fatal(err)
	}
	if requests != 1 || lastINM != `"v7"` {
		t.Fatalf("requests=%d If-None-Match=%q, want one conditional request", requests, lastINM)
	}
	if run.ID != 42 || run.HeadSHA != "abc" {
		t.Fatalf("run = %+v, want the cached metadata", run)
	}
}

// A conditional request that fails still has usable final metadata for a
// completed run.
func TestGetRunFallsBackToCacheOnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"message":"boom"}`)
	}))
	defer srv.Close()

	cached := github.Run{ID: 42, Attempt: 1, Status: "completed", Conclusion: "success"}
	store := &fakeRunCache{run: cached, etag: `"v7"`, ok: true}

	run, err := getRun(context.Background(), newClientFor(t, srv.URL), store, github.Repo{Owner: "o", Name: "r"}, 42, 1)
	if err != nil {
		t.Fatalf("a completed cached run must survive a failed re-fetch: %v", err)
	}
	if run.ID != 42 {
		t.Fatalf("run = %+v, want the cached copy", run)
	}
}

// Without a cache, the fetch is unconditional and still works.
func TestGetRunWithoutCache(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("If-None-Match"); got != "" {
			t.Errorf("unexpected If-None-Match %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":42,"attempt":1,"status":"completed","conclusion":"success"}`)
	}))
	defer srv.Close()

	run, err := getRun(context.Background(), newClientFor(t, srv.URL), nil, github.Repo{Owner: "o", Name: "r"}, 42, 0)
	if err != nil {
		t.Fatal(err)
	}
	if run.ID != 42 {
		t.Fatalf("run = %+v", run)
	}
}
