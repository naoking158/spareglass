// Package update finds out whether a newer spareglass release is published
// on GitHub.
//
// A check asks the GitHub Releases API at most once a day per computer (the
// answer is cached in the config directory), so it stays far below the
// unauthenticated limit of 60 requests an hour. A host running a prerelease
// is offered prereleases too; one running a stable release only stable ones.
package update

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

// DefaultAPI is the GitHub API URL of spareglass's repository.
const DefaultAPI = "https://api.github.com/repos/naoking158/spareglass"

// releasePage is where people download a release; the version goes last.
const releasePage = "https://github.com/naoking158/spareglass/releases/tag/v"

// releaseDownload is where release files are, followed by v<version>/<name>.
const releaseDownload = "https://github.com/naoking158/spareglass/releases/download/v"

// APIEnv replaces DefaultAPI; tests point it at a fake GitHub.
const APIEnv = "SPAREGLASS_UPDATE_API"

// DisableEnv turns update checks off when set to a non-empty value other than "0".
const DisableEnv = "SPAREGLASS_NO_UPDATE_CHECK"

// CacheTTL is how long a check's answer is reused.
const CacheTTL = 24 * time.Hour

// Release is a published release newer than the running version.
type Release struct {
	// Version has no leading "v", like the running version ("0.1.0").
	Version string `json:"version"`
	// URL is the release's page on GitHub, built from Version.
	URL        string  `json:"url"`
	Prerelease bool    `json:"prerelease"`
	Assets     []Asset `json:"assets,omitempty"`
}

// Asset is a file attached to a release.
type Asset struct {
	Name string `json:"name"`
	URL  string `json:"url"`
	Size int64  `json:"size"`
	// Digest is GitHub's "sha256:<hex>" of the file, when it reports one.
	Digest string `json:"digest,omitempty"`
}

// Enabled reports whether a host running version should look for updates.
// Development ("dev") and snapshot builds never do; otherwise on says
// whether the config and flags allow it, and DisableEnv can still turn it off.
func Enabled(version string, on bool) bool {
	if !semver.IsValid("v"+version) || strings.Contains(version, "SNAPSHOT") || !on {
		return false
	}
	v := os.Getenv(DisableEnv)
	return v == "" || v == "0"
}

// Checker looks for a release newer than Current.
type Checker struct {
	// Current is the running version, e.g. "0.1.0-rc.6"; see Enabled.
	Current string
	// API is the repository's API URL; DefaultAPI when empty.
	API string
	// CachePath is where the last answer is kept; no cache when empty.
	CachePath string
	// Client defaults to a client with a 10-second timeout.
	Client *http.Client
	// Now defaults to time.Now.
	Now func() time.Time
}

type cacheFile struct {
	CheckedAt time.Time `json:"checked_at"`
	// Current is the version that checked: the answer depends on it.
	Current string   `json:"current"`
	Latest  *Release `json:"latest,omitempty"`
}

// Cached returns the newer release from a cached answer, without touching
// the network. It returns nil when there is none or the cache belongs to
// another version.
func (c *Checker) Cached() *Release {
	cf, ok := c.readCache()
	if !ok {
		return nil
	}
	return c.newer(cf.Latest)
}

// Check returns the newest release that is newer than Current, or nil when
// Current is up to date. It reuses an answer younger than CacheTTL.
func (c *Checker) Check(ctx context.Context) (*Release, error) {
	// A check time in the future (the clock went back) counts as stale.
	if cf, ok := c.readCache(); ok && c.now().Sub(cf.CheckedAt) < CacheTTL && !cf.CheckedAt.After(c.now()) {
		return c.newer(cf.Latest), nil
	}
	latest, err := c.fetch(ctx)
	if err != nil {
		return nil, err
	}
	c.writeCache(cacheFile{CheckedAt: c.now(), Current: c.Current, Latest: latest})
	return c.newer(latest), nil
}

// newer returns r if it is newer than Current. The URLs are built from the
// version (invalid versions never compare as newer) and the file names, so
// neither the network nor the cache file decides where the page links to or
// where an update downloads from. Only a fake GitHub (APIEnv, for tests)
// serves its own files.
func (c *Checker) newer(r *Release) *Release {
	if r == nil || semver.Compare("v"+r.Version, "v"+c.Current) <= 0 {
		return nil
	}
	out := *r
	out.URL = releasePage + r.Version
	if c.api() == DefaultAPI {
		out.Assets = make([]Asset, len(r.Assets))
		for i, a := range r.Assets {
			a.URL = releaseDownload + r.Version + "/" + url.PathEscape(a.Name)
			out.Assets[i] = a
		}
	}
	return &out
}

func (c *Checker) api() string {
	if c.API != "" {
		return c.API
	}
	return cmp.Or(os.Getenv(APIEnv), DefaultAPI)
}

type apiRelease struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
		Size               int64  `json:"size"`
		Digest             string `json:"digest"`
	} `json:"assets"`
	Draft      bool `json:"draft"`
	Prerelease bool `json:"prerelease"`
}

// fetch returns the newest release on Current's channel, or nil if none.
func (c *Checker) fetch(ctx context.Context) (*Release, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(c.api(), "/")+"/releases?per_page=100", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "spareglass/"+c.Current)
	client := c.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub releases: %s", res.Status)
	}
	var list []apiRelease
	if err := json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(&list); err != nil {
		return nil, fmt.Errorf("GitHub releases: %w", err)
	}
	wantPre := semver.Prerelease("v"+c.Current) != ""
	var best *Release
	for _, r := range list {
		v := "v" + strings.TrimPrefix(r.TagName, "v")
		if r.Draft || (r.Prerelease && !wantPre) || !semver.IsValid(v) || semver.Build(v) != "" {
			continue
		}
		if best == nil || semver.Compare(v, "v"+best.Version) > 0 {
			best = &Release{Version: strings.TrimPrefix(v, "v"), URL: releasePage + strings.TrimPrefix(v, "v"), Prerelease: r.Prerelease}
			for _, a := range r.Assets {
				best.Assets = append(best.Assets, Asset{Name: a.Name, URL: a.BrowserDownloadURL, Size: a.Size, Digest: a.Digest})
			}
		}
	}
	return best, nil
}

func (c *Checker) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Checker) readCache() (cacheFile, bool) {
	var cf cacheFile
	if c.CachePath == "" {
		return cf, false
	}
	b, err := os.ReadFile(c.CachePath)
	if err != nil || json.Unmarshal(b, &cf) != nil || cf.Current != c.Current {
		return cf, false
	}
	return cf, true
}

func (c *Checker) writeCache(cf cacheFile) {
	if c.CachePath == "" {
		return
	}
	b, _ := json.MarshalIndent(cf, "", "  ")
	if err := os.MkdirAll(filepath.Dir(c.CachePath), 0o755); err != nil {
		return
	}
	f, err := os.CreateTemp(filepath.Dir(c.CachePath), "update-*.tmp")
	if err != nil {
		return
	}
	_, err = f.Write(append(b, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), c.CachePath)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
}
