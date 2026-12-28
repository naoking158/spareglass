package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/naoking158/spareglass/internal/update"
)

// TestSelfUpdate builds spareglass 0.0.1 into a release folder and a 0.0.2
// release archive, serves the archive from a fake GitHub, and updates the
// running 0.0.1 host through its host page API. It checks that 0.0.2 then
// runs from the same folder and removes the old files.
//
// It starts a real host, which removes leftover spareglass virtual displays
// on macOS, so it runs only when SPAREGLASS_UPDATE_E2E=1 (CI sets it).
func TestSelfUpdate(t *testing.T) {
	if os.Getenv("SPAREGLASS_UPDATE_E2E") != "1" {
		t.Skip("set SPAREGLASS_UPDATE_E2E=1 to run (starts a real host)")
	}
	asset := update.AssetName("0.0.2", runtime.GOOS, runtime.GOARCH)
	if asset == "" {
		t.Skipf("no self-update on %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	exe := "spareglass"
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}

	// The 0.0.1 release folder.
	install := filepath.Join(t.TempDir(), "spareglass_0.0.1")
	build(t, "0.0.1", filepath.Join(install, exe))
	writeFile(t, filepath.Join(install, "HOW-TO-USE.txt"), "0.0.1")
	writeFile(t, filepath.Join(install, "ffmpeg"), "0.0.1")
	_ = os.Mkdir(filepath.Join(install, "driver"), 0o755)
	writeFile(t, filepath.Join(install, "driver", "setup.exe"), "0.0.1")

	// The 0.0.2 archive, laid out as goreleaser does.
	newExe := filepath.Join(t.TempDir(), exe)
	build(t, "0.0.2", newExe)
	archive := zipRelease(t, strings.TrimSuffix(asset, ".zip"), map[string]string{exe: newExe}, map[string]string{"HOW-TO-USE.txt": "0.0.2", "ffmpeg": "0.0.2", "driver/setup.exe": "0.0.2"})
	sum := sha256.Sum256(archive)
	sums := fmt.Sprintf("%x  %s\n", sum, asset)

	var gh *httptest.Server
	gh = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"tag_name": "v0.0.2",
				"assets": []map[string]any{
					{"name": asset, "browser_download_url": gh.URL + "/dl/" + asset, "size": len(archive), "digest": fmt.Sprintf("sha256:%x", sum)},
					{"name": "checksums.txt", "browser_download_url": gh.URL + "/dl/checksums.txt", "size": len(sums)},
				},
			}})
		case "/dl/" + asset:
			_, _ = w.Write(archive)
		case "/dl/checksums.txt":
			_, _ = io.WriteString(w, sums)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(gh.Close)

	// The host's output goes to a pipe that the restarted host inherits too.
	home := t.TempDir()
	out := newOutput(t)
	cmd := exec.Command(filepath.Join(install, exe), "serve", "--no-open", "--test-pattern", "--addr", "127.0.0.1:0")
	cmd.Env = append(os.Environ(), "HOME="+home, "AppData="+home, "XDG_CONFIG_HOME="+home, update.APIEnv+"="+gh.URL, update.DisableEnv+"=")
	cmd.Stdout, cmd.Stderr = out.w, out.w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	old := out.hostPage(t, 0)
	waitState(t, old, func(st map[string]any) bool {
		u, _ := st["update"].(map[string]any)
		return u != nil && u["version"] == "0.0.2" && u["self"] == true
	})
	if code := post(t, old, "/api/update", `{"version":"0.0.2"}`); code != http.StatusAccepted {
		t.Fatalf("POST /api/update = %d\n%s", code, out)
	}

	updated := out.hostPage(t, 1)
	st := waitState(t, updated, func(map[string]any) bool { return true })
	if st["update"] != nil {
		t.Errorf("the updated host still offers an update: %v", st["update"])
	}
	if !strings.Contains(out.String(), `msg="spareglass was updated" from=0.0.1 to=0.0.2`) {
		t.Errorf("no update log line in:\n%s", out)
	}
	if v, err := exec.Command(filepath.Join(install, exe), "version").Output(); err != nil || !strings.Contains(string(v), "spareglass 0.0.2 ") {
		t.Errorf("installed version = %q, %v", v, err)
	}
	for _, name := range []string{"HOW-TO-USE.txt", "ffmpeg", "driver/setup.exe"} {
		if got, _ := os.ReadFile(filepath.Join(install, filepath.FromSlash(name))); string(got) != "0.0.2" {
			t.Errorf("%s = %q, want the new one", name, got)
		}
	}
	deadline := time.Now().Add(40 * time.Second)
	for update.Leftover(install) != "" {
		if time.Now().After(deadline) {
			t.Fatalf("%s is still there", update.PreviousDirName)
		}
		time.Sleep(200 * time.Millisecond)
	}

	if code := post(t, updated, "/api/stop", ""); code != http.StatusNoContent {
		t.Fatalf("POST /api/stop = %d", code)
	}
	out.waitFor(t, func(s string) bool { return strings.Count(s, "shutting down") >= 2 })
	// On Windows the restarted host is not cmd's process; wait until it has
	// let go of the binary so the temp folder can be removed.
	deadline = time.Now().Add(20 * time.Second)
	for runtime.GOOS == "windows" && os.Rename(filepath.Join(install, exe), filepath.Join(install, "gone.exe")) != nil {
		if time.Now().After(deadline) {
			t.Fatal("the updated host did not exit")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func build(t *testing.T, version, dst string) {
	t.Helper()
	cmd := exec.Command("go", "build", "-ldflags", "-X main.version="+version, "-o", dst, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
}

func writeFile(t *testing.T, p, body string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// zipRelease makes a release zip whose files sit in the folder top: files
// are copied from disk (executable), texts are written as given.
func zipRelease(t *testing.T, top string, files, texts map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	add := func(name string, mode os.FileMode, body []byte) {
		h := &zip.FileHeader{Name: top + "/" + name, Method: zip.Deflate}
		h.SetMode(mode)
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(body)
	}
	for name, src := range files {
		b, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		add(name, 0o755, b)
	}
	for name, body := range texts {
		add(name, 0o644, []byte(body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// output collects what the hosts print.
type output struct {
	w  *os.File
	mu sync.Mutex
	b  strings.Builder
}

func newOutput(t *testing.T) *output {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	o := &output{w: w}
	go func() {
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			o.mu.Lock()
			o.b.WriteString(sc.Text() + "\n")
			o.mu.Unlock()
		}
	}()
	t.Cleanup(func() { w.Close() })
	return o
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

func (o *output) waitFor(t *testing.T, ok func(string) bool) string {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		s := o.String()
		if ok(s) {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out; output:\n%s", s)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

var hostPageRE = regexp.MustCompile(`Host page \(approve devices, quit\): (http://127\.0\.0\.1:\d+)/#([0-9a-f]+)`)

type hostPage struct{ base, token string }

// hostPage returns the n-th host page address the hosts printed.
func (o *output) hostPage(t *testing.T, n int) hostPage {
	t.Helper()
	s := o.waitFor(t, func(s string) bool { return len(hostPageRE.FindAllString(s, -1)) > n })
	m := hostPageRE.FindAllStringSubmatch(s, -1)[n]
	return hostPage{m[1], m[2]}
}

func post(t *testing.T, h hostPage, path, body string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.base+path, strings.NewReader(body))
	req.Header.Set("X-Spareglass-Token", h.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

func waitState(t *testing.T, h hostPage, ok func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		req, _ := http.NewRequest(http.MethodGet, h.base+"/api/state", nil)
		req.Header.Set("X-Spareglass-Token", h.token)
		if res, err := http.DefaultClient.Do(req); err == nil {
			var st map[string]any
			err = json.NewDecoder(res.Body).Decode(&st)
			res.Body.Close()
			if err == nil && ok(st) {
				return st
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("host page %s never reached the expected state", h.base)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
