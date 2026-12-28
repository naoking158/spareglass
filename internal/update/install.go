package update

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The folders an update leaves next to the binary. workDirName holds the
// download while it is checked; PreviousDirName keeps the replaced files
// until the new version is listening.
const (
	workDirName     = ".spareglass-update"
	PreviousDirName = ".spareglass-previous"
)

// Install is the folder a release archive was extracted to, which an update
// replaces in place.
type Install struct {
	// Dir holds the binary, the bundled ffmpeg and HOW-TO-USE.txt.
	Dir string
	// Exe is the binary's file name ("spareglass" or "spareglass.exe").
	Exe string
	// goos and goarch pick the release archive (see AssetName).
	goos, goarch string
}

// AssetName is the release archive for goos/goarch, as .goreleaser.yml
// names it, or "" when spareglass cannot update itself there.
func AssetName(version, goos, goarch string) string {
	switch {
	case goos == "darwin":
		return "spareglass_" + version + "_mac.zip"
	case goos == "windows" && goarch == "amd64":
		return "spareglass_" + version + "_windows_x64.zip"
	}
	return ""
}

// packageManagerDirs mark binaries a package manager owns: replacing them
// would leave the package manager out of step.
var packageManagerDirs = []string{"/Cellar/", "/homebrew/", "/nix/store/", `\scoop\apps\`, `\WinGet\Packages\`, `\chocolatey\`}

// Locate finds the release folder the binary at exe was started from. The
// error says why spareglass cannot replace that folder itself; the host
// then only links to the download page.
func Locate(exe, goos, goarch string) (*Install, error) {
	if AssetName("0", goos, goarch) == "" {
		return nil, fmt.Errorf("spareglass cannot update itself on %s/%s", goos, goarch)
	}
	if exe == "" {
		return nil, errors.New("the path of the running binary is unknown")
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	dir := filepath.Dir(exe)
	lower := strings.ToLower(dir + string(filepath.Separator))
	for _, m := range packageManagerDirs {
		if strings.Contains(lower, strings.ToLower(m)) {
			return nil, fmt.Errorf("%s is managed by a package manager; update it there", dir)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "HOW-TO-USE.txt")); err != nil {
		return nil, errors.New("not started from an extracted release folder")
	}
	f, err := os.CreateTemp(dir, ".spareglass-write-test-*")
	if err != nil {
		return nil, fmt.Errorf("cannot write to %s: %w", dir, err)
	}
	f.Close()
	_ = os.Remove(f.Name())
	return &Install{Dir: dir, Exe: filepath.Base(exe), goos: goos, goarch: goarch}, nil
}

// ExePath returns the binary's full path.
func (in *Install) ExePath() string { return filepath.Join(in.Dir, in.Exe) }

// Leftover returns the folder of files an update replaced, if it is still
// there: the new version has not started listening since.
func Leftover(dir string) string {
	p := filepath.Join(dir, PreviousDirName)
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	return p
}
