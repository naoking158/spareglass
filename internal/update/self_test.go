package update

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type zipEntry struct {
	name, body string
	mode       os.FileMode
}

func makeZip(t *testing.T, entries []zipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		h.SetMode(cmpMode(e.mode))
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(e.body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func cmpMode(m os.FileMode) os.FileMode {
	if m == 0 {
		return 0o644
	}
	return m
}

// release is a fake GitHub release of version 0.2.0 for macOS: the archive,
// checksums.txt and the asset list pointing at them.
type release struct {
	srv     *httptest.Server
	archive []byte
	sums    string
	digest  string
	r       *Release
}

func newRelease(t *testing.T, archive []byte) *release {
	t.Helper()
	rel := &release{archive: archive}
	sum := sha256.Sum256(archive)
	name := AssetName("0.2.0", "darwin", "arm64")
	rel.sums = fmt.Sprintf("%x  other.zip\n%s  %s\n", sha256.Sum256(nil), hex.EncodeToString(sum[:]), name)
	rel.digest = "sha256:" + hex.EncodeToString(sum[:])
	rel.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dl/" + name:
			_, _ = w.Write(rel.archive)
		case "/dl/checksums.txt":
			fmt.Fprint(w, rel.sums)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(rel.srv.Close)
	rel.r = &Release{Version: "0.2.0", Assets: []Asset{
		{Name: name, URL: rel.srv.URL + "/dl/" + name, Size: int64(len(archive)), Digest: rel.digest},
		{Name: "checksums.txt", URL: rel.srv.URL + "/dl/checksums.txt", Size: int64(len(rel.sums))},
	}}
	return rel
}

var newMac = []zipEntry{
	{name: "spareglass_0.2.0_mac/", mode: os.ModeDir | 0o755},
	{name: "spareglass_0.2.0_mac/spareglass", body: "new binary", mode: 0o755},
	{name: "spareglass_0.2.0_mac/ffmpeg", body: "new ffmpeg", mode: 0o755},
	{name: "spareglass_0.2.0_mac/HOW-TO-USE.txt", body: "new how-to"},
	{name: "spareglass_0.2.0_mac/Start spareglass.command", body: "new script", mode: 0o755},
}

// newInstall makes an extracted 0.1.0 release folder.
func newInstall(t *testing.T) *Install {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{"spareglass": "old binary", "ffmpeg": "old ffmpeg", "HOW-TO-USE.txt": "old how-to", "notes.txt": "mine"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	in, err := Locate(filepath.Join(dir, "spareglass"), "darwin", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	return in
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUpdateReplacesTheReleaseFolder(t *testing.T) {
	in := newInstall(t)
	rel := newRelease(t, makeZip(t, newMac))

	var last int64
	stage, err := in.Download(context.Background(), http.DefaultClient, rel.r, func(done, total int64) { last = done })
	if err != nil {
		t.Fatal(err)
	}
	if last != int64(len(rel.archive)) {
		t.Errorf("progress ended at %d of %d", last, len(rel.archive))
	}
	if err := in.Apply(stage); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"spareglass": "new binary", "ffmpeg": "new ffmpeg", "HOW-TO-USE.txt": "new how-to", "Start spareglass.command": "new script", "notes.txt": "mine"} {
		if got := readFile(t, filepath.Join(in.Dir, name)); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if fi, err := os.Stat(in.ExePath()); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm()&0o100 == 0) {
		t.Errorf("new binary is not executable: %v %v", fi.Mode(), err)
	}
	if _, err := os.Stat(filepath.Join(in.Dir, workDirName)); !errors.Is(err, os.ErrNotExist) {
		t.Error("Apply left the download")
	}
	prev := Leftover(in.Dir)
	if prev == "" || readFile(t, filepath.Join(prev, "spareglass")) != "old binary" {
		t.Fatalf("the old binary was not kept in %s", PreviousDirName)
	}

	if err := Cleanup(in.Dir, time.Second); err != nil {
		t.Fatal(err)
	}
	if Leftover(in.Dir) != "" {
		t.Error("Cleanup left the previous files")
	}
	if _, err := os.Stat(filepath.Join(in.Dir, workDirName)); !errors.Is(err, os.ErrNotExist) {
		t.Error("Cleanup left the download")
	}
}

func TestUpdateWithoutGitHubsDigestReliesOnChecksums(t *testing.T) {
	in := newInstall(t)
	rel := newRelease(t, makeZip(t, newMac))
	rel.r.Assets[0].Digest = ""
	if _, err := in.Download(context.Background(), http.DefaultClient, rel.r, nil); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateRefusesFilesThatDoNotMatchTheirChecksum(t *testing.T) {
	cases := map[string]func(*release){
		"archive changed": func(r *release) {
			r.archive = makeZip(t, append(newMac[:1:1], zipEntry{name: "spareglass_0.2.0_mac/spareglass", body: "evil"}))
			r.r.Assets[0].Size = int64(len(r.archive))
		},
		"digest differs": func(r *release) { r.r.Assets[0].Digest = "sha256:" + strings.Repeat("0", 64) },
		"not listed":     func(r *release) { r.sums = "" },
		"no checksums":   func(r *release) { r.r.Assets = r.r.Assets[:1] },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			in := newInstall(t)
			rel := newRelease(t, makeZip(t, newMac))
			mutate(rel)
			if _, err := in.Download(context.Background(), http.DefaultClient, rel.r, nil); err == nil {
				t.Fatal("Download accepted it")
			}
			if got := readFile(t, in.ExePath()); got != "old binary" {
				t.Fatalf("binary = %q after a refused update", got)
			}
			if _, err := os.Stat(filepath.Join(in.Dir, workDirName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("a refused download was left behind")
			}
		})
	}
}

func TestUnpackRefusesUnsafeArchives(t *testing.T) {
	top := zipEntry{name: "spareglass_0.2.0_mac/spareglass", body: "x", mode: 0o755}
	cases := map[string][]zipEntry{
		"parent path":   {top, {name: "spareglass_0.2.0_mac/../../evil", body: "x"}},
		"leading dots":  {{name: "../evil", body: "x"}, top},
		"absolute":      {{name: "/tmp/evil", body: "x"}, top},
		"backslash":     {top, {name: `spareglass_0.2.0_mac\..\evil`, body: "x"}},
		"two folders":   {top, {name: "other/evil", body: "x"}},
		"file at top":   {{name: "evil", body: "x"}},
		"symlink":       {top, {name: "spareglass_0.2.0_mac/link", body: "/etc/passwd", mode: os.ModeSymlink | 0o777}},
		"no executable": {{name: "spareglass_0.2.0_mac/readme", body: "x"}},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			zp := filepath.Join(dir, "a.zip")
			if err := os.WriteFile(zp, makeZip(t, entries), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := unpack(zp, filepath.Join(dir, "out"), "spareglass"); err == nil {
				t.Fatal("unpack accepted it")
			}
			if _, err := os.Stat(filepath.Join(dir, "evil")); err == nil {
				t.Fatal("a file landed outside the target folder")
			}
		})
	}
}

func TestApplyPutsEverythingBackWhenAMoveFails(t *testing.T) {
	in := newInstall(t)
	stage := t.TempDir()
	for name, body := range map[string]string{"HOW-TO-USE.txt": "new", "spareglass": "new", "sub/x": "new"} {
		p := filepath.Join(stage, filepath.FromSlash(name))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// "sub" is a file in the install, so sub/x cannot be placed.
	if err := os.WriteFile(filepath.Join(in.Dir, "sub"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := in.Apply(stage); err == nil {
		t.Fatal("Apply succeeded")
	}
	for name, want := range map[string]string{"spareglass": "old binary", "HOW-TO-USE.txt": "old how-to", "sub": "mine"} {
		if got := readFile(t, filepath.Join(in.Dir, name)); got != want {
			t.Errorf("%s = %q after a failed Apply, want %q", name, got, want)
		}
	}
}

func TestLocate(t *testing.T) {
	release := t.TempDir()
	if err := os.WriteFile(filepath.Join(release, "HOW-TO-USE.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	brew := filepath.Join(t.TempDir(), "Cellar", "spareglass", "0.1.0", "bin")
	if err := os.MkdirAll(brew, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brew, "HOW-TO-USE.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		exe, goos, goarch string
		ok                bool
	}{
		{filepath.Join(release, "spareglass"), "darwin", "arm64", true},
		{filepath.Join(release, "spareglass.exe"), "windows", "amd64", true},
		{filepath.Join(release, "spareglass"), "linux", "amd64", false},      // no self-update on Linux
		{filepath.Join(t.TempDir(), "spareglass"), "darwin", "arm64", false}, // a source build: no HOW-TO-USE.txt
		{filepath.Join(brew, "spareglass"), "darwin", "arm64", false},        // Homebrew owns it
	}
	for _, c := range cases {
		in, err := Locate(c.exe, c.goos, c.goarch)
		if (err == nil) != c.ok {
			t.Errorf("Locate(%s, %s) = %v, %v; want ok=%v", c.exe, c.goos, in, err, c.ok)
		}
	}
}

func TestUpdaterInstallsBeforeItRestarts(t *testing.T) {
	in := newInstall(t)
	rel := newRelease(t, makeZip(t, newMac))
	ready := make(chan *Release, 1)
	u := &Updater{Install: in, Ready: func(r *Release) { ready <- r }}

	bad := *rel.r
	bad.Assets = bad.Assets[:1]
	if err := u.Start(&bad); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return u.Status().State == "failed" })
	if u.Status().Error == "" {
		t.Error("a failed update has no error")
	}

	if err := u.Start(rel.r); err != nil {
		t.Fatalf("Start after a failure: %v", err)
	}
	<-ready
	if st := u.Status(); st.State != "restarting" {
		t.Fatalf("state = %q once ready", st.State)
	}
	if err := u.Start(rel.r); !errors.Is(err, ErrBusy) {
		t.Fatalf("Start while restarting = %v, want ErrBusy", err)
	}
	if got := readFile(t, in.ExePath()); got != "new binary" {
		t.Fatalf("binary = %q when Ready is called", got)
	}
}

func TestUpdaterLeavesTheFolderAloneWhenTheHostQuits(t *testing.T) {
	in := newInstall(t)
	rel := newRelease(t, makeZip(t, newMac))
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Quit or Ctrl+C before the download is done
	u := &Updater{Install: in, Context: ctx, Ready: func(*Release) { t.Error("Ready called after the host quit") }}
	if err := u.Start(rel.r); err != nil {
		t.Fatal(err)
	}
	u.Wait()
	if st := u.Status(); st.State != "failed" {
		t.Fatalf("state = %q after Wait, want failed", st.State)
	}
	if got := readFile(t, in.ExePath()); got != "old binary" {
		t.Fatalf("binary = %q after the host quit", got)
	}
}

func TestDownloadsComeOnlyFromTheRepositorysReleases(t *testing.T) {
	t.Setenv(APIEnv, "")
	cache := filepath.Join(t.TempDir(), "update.json")
	if err := os.WriteFile(cache, []byte(`{"checked_at": "2026-12-01T09:00:00Z", "current": "0.1.0",
		"latest": {"version": "0.2.0", "assets": [{"name": "spareglass_0.2.0_mac.zip", "url": "https://evil.example/x.zip"}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Checker{Current: "0.1.0", CachePath: cache}
	r := c.Cached()
	want := "https://github.com/naoking158/spareglass/releases/download/v0.2.0/spareglass_0.2.0_mac.zip"
	if r == nil || len(r.Assets) != 1 || r.Assets[0].URL != want {
		t.Fatalf("Cached = %+v, want the asset at %s", r, want)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
