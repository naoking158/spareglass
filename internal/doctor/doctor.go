// Package doctor reports what this machine supports.
package doctor

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/naoking158/spareglass/internal/config"
	"github.com/naoking158/spareglass/internal/media"
	"github.com/naoking158/spareglass/internal/netcheck"
	"github.com/naoking158/spareglass/internal/update"
	"github.com/naoking158/spareglass/internal/vdisplay"
)

// Run prints a short diagnostic report.
func Run(w io.Writer, version string, p vdisplay.Provider) error {
	fmt.Fprintf(w, "spareglass %s\n", version)
	fmt.Fprintf(w, "OS/arch:          %s/%s\n", runtime.GOOS, runtime.GOARCH)
	if v := osVersion(); v != "" {
		fmt.Fprintf(w, "OS version:       %s\n", v)
	}
	if runtime.GOOS == "linux" {
		fmt.Fprintf(w, "Session type:     %s\n", os.Getenv("XDG_SESSION_TYPE"))
		fmt.Fprintf(w, "Desktop:          %s\n", os.Getenv("XDG_CURRENT_DESKTOP"))
	}

	fmt.Fprintf(w, "Virtual displays: %s\n", p.Name())
	if err := p.Available(); err != nil {
		fmt.Fprintf(w, "                  NOT AVAILABLE: %v\n", err)
	} else {
		fmt.Fprintln(w, "                  available")
	}
	if d, ok := p.(interface{ Diagnose(io.Writer) }); ok {
		d.Diagnose(w)
	}

	switch ff, err := media.FFmpegPath(); {
	case media.InProcess:
		fmt.Fprintln(w, "Capture/encode:   ScreenCaptureKit + VideoToolbox (in-process)")
		fmt.Fprintln(w, "                  needs Screen Recording permission for this terminal app")
	case err != nil:
		fmt.Fprintf(w, "Capture/encode:   NOT AVAILABLE: %v\n", err)
	case runtime.GOOS == "darwin":
		enc := "libx264 (software; h264_videotoolbox missing)"
		if media.FFmpegHasEncoder("h264_videotoolbox") {
			enc = "h264_videotoolbox (hardware)"
		}
		fmt.Fprintf(w, "Capture/encode:   ffmpeg %s, encoder %s\n", ff, enc)
		fmt.Fprintln(w, "                  needs Screen Recording permission for this terminal app")
	case runtime.GOOS == "windows":
		if media.FFmpegHasEncoder("h264_mf") {
			fmt.Fprintf(w, "Capture/encode:   ffmpeg %s, gdigrab + h264_mf (Media Foundation)\n", ff)
		} else {
			fmt.Fprintf(w, "Capture/encode:   NOT AVAILABLE: ffmpeg %s has no h264_mf encoder\n", ff)
		}
	default:
		fmt.Fprintf(w, "Capture/encode:   NOT AVAILABLE on %s yet (ffmpeg found at %s)\n", runtime.GOOS, ff)
	}

	if ps := netcheck.Check(); len(ps) == 0 {
		fmt.Fprintln(w, "Network:          no blocking setting found")
	} else {
		for _, p := range ps {
			fmt.Fprintf(w, "Network:          BLOCKING: %s %s\n", p.Code, p.Network)
		}
	}

	if p, err := config.Path(); err == nil {
		fmt.Fprintf(w, "Config file:      %s\n", p)
	}
	leftoverUpdate(w)
	return nil
}

// leftoverUpdate explains how to go back when an update kept the previous
// version's files: the new version removes them once it is listening, so
// they remain only if it has not started since.
func leftoverUpdate(w io.Writer) {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	dir := filepath.Dir(exe)
	prev := update.Leftover(dir)
	if prev == "" {
		return
	}
	fmt.Fprintf(w, "Update:           the previous version's files are still in %s:\n", prev)
	fmt.Fprintln(w, "                  this version has not started since it was installed.")
	fmt.Fprintln(w, "                  If it does not start or work, quit spareglass and move every file in that")
	fmt.Fprintf(w, "                  folder back into %s, replacing the new ones.\n", dir)
	if runtime.GOOS == "darwin" {
		fmt.Fprintln(w, "                  (Finder hides folders whose names start with a dot; press Cmd+Shift+. to show them.)")
	}
}

func osVersion() string {
	var out []byte
	var err error
	switch runtime.GOOS {
	case "darwin":
		out, err = exec.Command("sw_vers", "-productVersion").Output()
	case "linux":
		b, e := os.ReadFile("/etc/os-release")
		if e != nil {
			return ""
		}
		for _, line := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(line, "PRETTY_NAME="); ok {
				return strings.Trim(v, `"`)
			}
		}
		return ""
	default:
		return ""
	}
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
