package update

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeGitHub serves body as the release list and counts requests.
func fakeGitHub(t *testing.T, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/releases" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

const releases = `[
  {"tag_name": "v0.2.0-rc.1", "html_url": "https://example.test/v0.2.0-rc.1", "prerelease": true},
  {"tag_name": "v0.3.0", "html_url": "https://example.test/draft", "draft": true},
  {"tag_name": "v0.1.1", "html_url": "https://example.test/v0.1.1"},
  {"tag_name": "v0.1.0", "html_url": "https://example.test/v0.1.0"},
  {"tag_name": "v0.1.0-rc.6", "html_url": "https://example.test/v0.1.0-rc.6", "prerelease": true},
  {"tag_name": "nightly", "html_url": "https://example.test/nightly"}
]`

func TestCheckFollowsTheRunningVersionsChannel(t *testing.T) {
	srv, _ := fakeGitHub(t, releases)
	cases := []struct {
		current, want string
	}{
		{"0.1.0-rc.5", "0.2.0-rc.1"}, // a prerelease is offered prereleases too
		{"0.1.0", "0.1.1"},           // a stable release only stable ones, never drafts
		{"0.1.1", ""},
		{"0.2.0-rc.1", ""},
	}
	for _, c := range cases {
		got, err := (&Checker{Current: c.current, API: srv.URL}).Check(context.Background())
		if err != nil {
			t.Fatalf("%s: %v", c.current, err)
		}
		if gotV := versionOf(got); gotV != c.want {
			t.Errorf("Check from %s = %q, want %q", c.current, gotV, c.want)
		}
	}
}

func TestCheckReusesItsAnswerForADay(t *testing.T) {
	srv, hits := fakeGitHub(t, releases)
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	c := &Checker{Current: "0.1.0", API: srv.URL, CachePath: filepath.Join(t.TempDir(), "update.json"), Now: func() time.Time { return now }}

	if c.Cached() != nil {
		t.Fatal("Cached before any check returned a release")
	}
	for range 2 {
		if r, err := c.Check(context.Background()); err != nil || versionOf(r) != "0.1.1" {
			t.Fatalf("Check = %v, %v", r, err)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("GitHub asked %d times within a day, want 1", hits.Load())
	}
	if got := versionOf(c.Cached()); got != "0.1.1" {
		t.Fatalf("Cached = %q, want 0.1.1", got)
	}

	now = now.Add(CacheTTL + time.Minute)
	if _, err := c.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 2 {
		t.Fatalf("GitHub asked %d times after a day, want 2", hits.Load())
	}

	// After an update the cached answer belongs to the old version.
	updated := &Checker{Current: "0.1.1", API: srv.URL, CachePath: c.CachePath, Now: c.Now}
	if updated.Cached() != nil {
		t.Fatal("the updated version read the old version's answer")
	}
	if r, err := updated.Check(context.Background()); err != nil || r != nil {
		t.Fatalf("Check after updating = %v, %v; want up to date", r, err)
	}
	if hits.Load() != 3 {
		t.Fatalf("the updated version did not ask GitHub again")
	}
}

func TestCheckFailsFastWhenGitHubDoesNotAnswer(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-block }))
	t.Cleanup(func() { close(block); srv.Close() })

	c := &Checker{Current: "0.1.0", API: srv.URL, Client: &http.Client{Timeout: 100 * time.Millisecond}}
	start := time.Now()
	if _, err := c.Check(context.Background()); err == nil {
		t.Fatal("Check succeeded without an answer")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("Check took %s", d)
	}
}

func TestCheckReportsAnErrorStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	cache := filepath.Join(t.TempDir(), "update.json")
	c := &Checker{Current: "0.1.0", API: srv.URL, CachePath: cache}
	if _, err := c.Check(context.Background()); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("Check = %v, want a 403 error", err)
	}
	if c.Cached() != nil {
		t.Fatal("a failed check was cached")
	}
}

func TestCheckable(t *testing.T) {
	for v, want := range map[string]bool{
		"0.1.0":                       true,
		"0.1.0-rc.6":                  true,
		"dev":                         false,
		"":                            false,
		"0.1.0-rc.6-SNAPSHOT-8217173": false,
	} {
		if got := Checkable(v); got != want {
			t.Errorf("Checkable(%q) = %v, want %v", v, got, want)
		}
	}
}

func versionOf(r *Release) string {
	if r == nil {
		return ""
	}
	return r.Version
}
