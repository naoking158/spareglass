package update

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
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
  {"tag_name": "nightly", "html_url": "https://example.test/nightly"},
  {"tag_name": "v9.0.0+build.1", "html_url": "https://example.test/build"}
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
		if got != nil && got.URL != "https://github.com/naoking158/spareglass/releases/tag/v"+c.want {
			t.Errorf("Check from %s: URL = %q", c.current, got.URL)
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

	// A clock set back makes the cached answer look like it comes from the
	// future: ask again instead of trusting it for days.
	now = now.Add(-48 * time.Hour)
	if _, err := c.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 3 {
		t.Fatalf("GitHub asked %d times after the clock went back, want 3", hits.Load())
	}

	// After an update the cached answer belongs to the old version.
	updated := &Checker{Current: "0.1.1", API: srv.URL, CachePath: c.CachePath, Now: c.Now}
	if updated.Cached() != nil {
		t.Fatal("the updated version read the old version's answer")
	}
	if r, err := updated.Check(context.Background()); err != nil || r != nil {
		t.Fatalf("Check after updating = %v, %v; want up to date", r, err)
	}
	if hits.Load() != 4 {
		t.Fatalf("the updated version did not ask GitHub again")
	}
}

func TestCachedLinksOnlyToTheReleasePage(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "update.json")
	if err := os.WriteFile(cache, []byte(`{"checked_at": "2026-12-01T09:00:00Z", "current": "0.1.0",
		"latest": {"version": "0.2.0", "url": "javascript:alert(1)\u001b]8;;"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Checker{Current: "0.1.0", CachePath: cache, Now: func() time.Time { return time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC) }}
	want := "https://github.com/naoking158/spareglass/releases/tag/v0.2.0"
	if r := c.Cached(); r == nil || r.URL != want {
		t.Fatalf("Cached = %+v, want URL %s", r, want)
	}
	if r, err := c.Check(context.Background()); err != nil || r == nil || r.URL != want {
		t.Fatalf("Check = %+v, %v; want URL %s", r, err, want)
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

func TestEnabled(t *testing.T) {
	cases := []struct {
		version string
		on      bool
		env     string
		want    bool
	}{
		{"0.1.0", true, "", true},
		{"0.1.0-rc.6", true, "0", true},
		{"0.1.0", false, "", false}, // update_check: false or --no-update-check
		{"0.1.0", true, "1", false}, // SPAREGLASS_NO_UPDATE_CHECK=1
		{"0.1.0", true, "true", false},
		{"dev", true, "", false},
		{"", true, "", false},
		{"0.1.0-rc.6-SNAPSHOT-8217173", true, "", false},
	}
	for _, c := range cases {
		t.Setenv(DisableEnv, c.env)
		if got := Enabled(c.version, c.on); got != c.want {
			t.Errorf("Enabled(%q, %v) with %s=%q = %v, want %v", c.version, c.on, DisableEnv, c.env, got, c.want)
		}
	}
}

func versionOf(r *Release) string {
	if r == nil {
		return ""
	}
	return r.Version
}
