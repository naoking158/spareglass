// Command spareglass turns any device with a web browser into an extra
// display for this computer.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"sync/atomic"
	"syscall"
	"time"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/naoking158/spareglass/internal/config"
	"github.com/naoking158/spareglass/internal/doctor"
	"github.com/naoking158/spareglass/internal/media"
	"github.com/naoking158/spareglass/internal/netcheck"
	"github.com/naoking158/spareglass/internal/netutil"
	"github.com/naoking158/spareglass/internal/pairing"
	"github.com/naoking158/spareglass/internal/server"
	"github.com/naoking158/spareglass/internal/update"
	"github.com/naoking158/spareglass/internal/vdisplay"
)

// Set by GoReleaser via -ldflags.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

const usage = `spareglass - use any browser as an extra display

Usage:
  spareglass [serve] [flags]   start the host (default)
  spareglass doctor            check what works on this machine
  spareglass install-driver    install the bundled virtual display driver (Windows)
  spareglass config path       print the config file location
  spareglass config show       print the effective config
  spareglass config init       write a config file with defaults
  spareglass devices           list browsers allowed to connect
  spareglass devices revoke ID forget one browser
  spareglass devices clear     forget every browser
  spareglass version           print version information

Run "spareglass serve -h" for serve flags.
`

func main() {
	args := os.Args[1:]
	cmd := "serve"
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		cmd, args = args[0], args[1:]
	}

	var err error
	switch cmd {
	case "serve":
		err = runServe(args)
		if up, ok := errors.AsType[*pendingRestart](err); ok {
			err = up.finish()
		}
	case "doctor":
		err = doctor.Run(os.Stdout, version, vdisplay.Default())
	case "install-driver":
		err = runInstallDriver()
	case "config":
		err = runConfig(args)
	case "devices":
		err = runDevices(args)
	case "version":
		fmt.Printf("spareglass %s (commit %s, built %s)\n", version, commit, date)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		holdWindow()
		os.Exit(1)
	}
}

func runServe(args []string) error {
	cfg, path, err := config.Load()
	if err != nil {
		return err
	}

	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	fs.StringVar(&cfg.Addr, "addr", cfg.Addr, "listen address (default: port 80, else 7878)")
	fs.IntVar(&cfg.FPS, "fps", cfg.FPS, "target frames per second")
	fs.IntVar(&cfg.BitrateKbps, "bitrate", cfg.BitrateKbps, "target video bitrate in kbps")
	fs.IntVar(&cfg.MaxClients, "max-clients", cfg.MaxClients, "maximum number of connected displays")
	fs.Float64Var(&cfg.RenderScale, "render-scale", cfg.RenderScale, "virtual display size in points relative to the client's CSS pixels (1 = legible; macOS makes it HiDPI for Retina clients)")
	fs.BoolVar(&cfg.NoHiDPI, "no-hidpi", cfg.NoHiDPI, "never make the display HiDPI, even for Retina clients (lower latency, softer text)")
	verbose := fs.Bool("v", false, "verbose logging")
	testPattern := fs.Bool("test-pattern", false, "stream ffmpeg's test pattern instead of the virtual display (to check the browser side)")
	noOpen := fs.Bool("no-open", false, "do not open the host page in the default browser")
	noUpdateCheck := fs.Bool("no-update-check", false, "do not ask GitHub whether a newer release is out (also: update_check in the config, "+update.DisableEnv+"=1)")
	_ = fs.Parse(args)

	if err := cfg.Validate(); err != nil {
		return err
	}

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(log)

	devicesPath, err := config.DevicesPath()
	if err != nil {
		return err
	}
	store, err := pairing.OpenStore(devicesPath)
	if err != nil {
		return err
	}

	// An update restarts spareglass with updatedFromEnv set to the old version.
	updatedFrom := os.Getenv(updatedFromEnv)
	_ = os.Unsetenv(updatedFromEnv)

	release, err := claimInstance(updatedFrom != "")
	if err != nil {
		return err
	}
	defer release()

	provider := vdisplay.Default()
	if !*testPattern {
		installDriverIfMissing(provider)
	}
	var displayProblem string
	if err := provider.Available(); err != nil {
		displayProblem = err.Error()
		log.Warn("virtual displays are not available; clients can connect but will not get a screen yet",
			"provider", provider.Name(), "err", err)
	} else if err := provider.CloseAll(); err != nil {
		log.Warn("removing leftover virtual displays", "err", err)
	}

	ln, err := listen(cfg.Addr, log)
	if err != nil {
		return err
	}
	hostLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen for the host page: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	ctx, quit := context.WithCancel(ctx) // the host page's Quit; signals stay handled during shutdown
	defer quit()

	pairer := pairing.NewPairer(ctx, store, pairing.NewTerminalApprover(os.Stdin, os.Stdout))
	var factory media.Factory // nil: the platform pipeline
	if *testPattern {
		factory = func(_ media.Display, fps, _ int) (media.Pipeline, error) {
			return media.NewFFmpegPipeline(media.TestPatternArgs(1280, 720, fps), fps)
		}
	}
	srv := server.New(server.Options{
		Config:      cfg,
		Pairer:      pairer,
		Provider:    provider,
		NewPipeline: factory,
		Logger:      log,
	})
	httpSrv := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}

	checker := newUpdateChecker(cfg.UpdateCheck && !*noUpdateCheck)
	install, installErr := update.Locate(executable(), runtime.GOOS, runtime.GOARCH)
	var updater *update.Updater
	restartCh := make(chan *update.Release, 1)
	if checker != nil && install != nil {
		updater = &update.Updater{Install: install, Context: ctx, Ready: func(r *update.Release) {
			log.Info("update installed; restarting", "version", r.Version)
			// Give the host page (it polls every second) time to see
			// "restarting", so it can tell the owner what happens next.
			time.AfterFunc(2*time.Second, func() { restartCh <- r })
		}}
		// On every way out, stop a download and let a replacement finish,
		// so spareglass never exits with the folder half replaced.
		defer func() {
			quit()
			updater.Wait()
		}()
	} else if checker != nil {
		log.Debug("updates will only be offered as a download", "reason", installErr)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	token := randomToken()
	hostSrv := &http.Server{Handler: srv.HostHandler(server.HostOptions{
		Token:           token,
		URLs:            func() []string { return netutil.LANURLs(port, "/1") },
		DisplayProblem:  displayProblem,
		NetworkProblems: watchNetwork(ctx, log),
		Stop:            quit,
		Update:          watchUpdates(ctx, checker, log),
		Updater:         updater,
	}), ReadHeaderTimeout: 10 * time.Second}

	errCh := make(chan error, 2)
	go func() { errCh <- httpSrv.Serve(ln) }()
	go func() { errCh <- hostSrv.Serve(hostLn) }()

	if updatedFrom != "" {
		log.Info("spareglass was updated", "from", updatedFrom, "to", version)
	}
	if install != nil {
		// Listening works, so the files an update replaced can go.
		go func() {
			if err := update.Cleanup(install.Dir, 30*time.Second); err != nil {
				log.Warn("could not remove the files of the previous version", "err", err)
			}
		}()
	}

	hostURL := fmt.Sprintf("http://127.0.0.1:%d/#%s", hostLn.Addr().(*net.TCPAddr).Port, token)
	printBanner(port, netutil.LANURLs(port, "/1"), cfg.MaxClients, len(store.List()), path, hostURL)
	if checker != nil {
		if r := checker.Cached(); r != nil {
			fmt.Printf("Update available: spareglass %s (this is %s). See the host page or %s\n\n", r.Version, version, r.URL)
		}
	}
	if !*noOpen {
		if err := openBrowser(hostURL); err != nil {
			log.Warn("could not open the host page; open it yourself", "url", hostURL, "err", err)
		}
	}

	// A Quit or Ctrl+C wins over a restart: the updated files stay, and
	// the next start runs the new version.
	var restartTo *update.Release
	select {
	case <-ctx.Done():
	case restartTo = <-restartCh:
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}

	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
	_ = hostSrv.Shutdown(shutdownCtx)
	srv.Close() // removes every virtual display we created
	if restartTo != nil {
		return &pendingRestart{install: install, release: restartTo} // main restarts once the instance claim is released
	}
	return nil
}

// updatedFromEnv tells a restarted spareglass which version it replaced.
const updatedFromEnv = "SPAREGLASS_UPDATED_FROM"

// pendingRestart is returned by runServe when an update is installed and
// the host has shut down to restart into it.
type pendingRestart struct {
	install *update.Install
	release *update.Release
}

func (p *pendingRestart) Error() string { return "restart into " + p.release.Version + " pending" }

// finish starts the new version with the same arguments.
func (p *pendingRestart) finish() error {
	fmt.Printf("Restarting into spareglass %s (was %s)...\n", p.release.Version, version)
	_ = os.Setenv(updatedFromEnv, version)
	if err := restart(p.install.ExePath()); err != nil {
		return fmt.Errorf("spareglass %s is in place but did not start: %w. Start it again; if it does not work, run \"spareglass doctor\"", p.release.Version, err)
	}
	return nil
}

// executable is the running binary's path, or "" if the OS does not say.
func executable() string {
	exe, _ := os.Executable()
	return exe
}

// watchNetwork rechecks the network settings every 15 seconds, since the
// host may join another network (a phone hotspot, say) while it runs, and
// returns the latest result.
func watchNetwork(ctx context.Context, log *slog.Logger) func() []netcheck.Problem {
	var latest atomic.Pointer[[]netcheck.Problem]
	empty := []netcheck.Problem{}
	latest.Store(&empty)
	go func() {
		for {
			ps := netcheck.Check()
			if len(ps) > 0 && !slices.Equal(ps, *latest.Load()) {
				log.Warn("network settings may stop display devices from connecting", "problems", ps)
			}
			latest.Store(&ps)
			select {
			case <-ctx.Done():
				return
			case <-time.After(15 * time.Second):
			}
		}
	}()
	return func() []netcheck.Problem { return *latest.Load() }
}

// newUpdateChecker returns nil when update checks are off: in development
// and snapshot builds, and when the config, a flag or update.DisableEnv
// turns them off.
func newUpdateChecker(enabled bool) *update.Checker {
	if !update.Enabled(version, enabled) {
		return nil
	}
	cache, err := config.UpdateCachePath()
	if err != nil {
		return nil
	}
	return &update.Checker{Current: version, CachePath: cache}
}

// watchUpdates looks for a newer release in the background, so starting
// never waits for the network. It looks again every hour the host stays up;
// the checker asks GitHub only when its cached answer is a day old, and a
// failed check (no network yet, say) is retried within the hour. It returns
// the latest answer, or nil when checks are off.
func watchUpdates(ctx context.Context, c *update.Checker, log *slog.Logger) func() *update.Release {
	if c == nil {
		return nil
	}
	var latest atomic.Pointer[update.Release]
	latest.Store(c.Cached())
	go func() {
		for {
			r, err := c.Check(ctx)
			if err != nil {
				log.Debug("update check failed", "err", err)
			} else {
				if r != nil && (latest.Load() == nil || latest.Load().Version != r.Version) {
					log.Info("a newer spareglass is available", "version", r.Version, "url", r.URL)
				}
				latest.Store(r)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Hour):
			}
		}
	}()
	return latest.Load
}

func randomToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// listen binds addr, or port 80 then 7878 when addr is empty.
func listen(addr string, log *slog.Logger) (net.Listener, error) {
	if addr != "" {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("listen on %s: %w", addr, err)
		}
		return ln, nil
	}
	ln, err := net.Listen("tcp", ":80")
	if err == nil {
		return ln, nil
	}
	log.Info("port 80 unavailable, using 7878", "err", err)
	ln, err = net.Listen("tcp", ":7878")
	if err != nil {
		return nil, fmt.Errorf("listen on :80 and :7878 failed: %w", err)
	}
	return ln, nil
}

func printBanner(port int, urls []string, displays, paired int, cfgPath, hostURL string) {
	fmt.Println()
	fmt.Println("spareglass is running.")
	fmt.Println("Host page (approve devices, quit): " + hostURL)
	if len(urls) == 0 {
		host := "<this-computer-ip>"
		if port != 80 {
			host = fmt.Sprintf("%s:%d", host, port)
		}
		fmt.Printf("  No LAN address found. Open http://%s/1 on the other device.\n", host)
	} else {
		if qr, err := qrcode.New(urls[0], qrcode.Low); err == nil {
			fmt.Print(qr.ToSmallString(false))
		}
		fmt.Println("On the device you want to use as a display, open:")
		for _, u := range urls {
			fmt.Println("  " + u)
		}
		if displays > 1 {
			fmt.Printf("  (/1 to /%d choose the display)\n", displays)
		}
	}
	fmt.Printf("New browsers ask for approval on the host page or here. Paired browsers: %d (manage on the host page or with \"spareglass devices\").\n", paired)
	fmt.Printf("Config: %s\n", cfgPath)
	fmt.Println("Press Ctrl+C to stop.")
	fmt.Println()
}

func runDevices(args []string) error {
	p, err := config.DevicesPath()
	if err != nil {
		return err
	}
	store, err := pairing.OpenStore(p)
	if err != nil {
		return err
	}
	if len(args) == 0 || args[0] == "list" {
		list := store.List()
		if len(list) == 0 {
			fmt.Println("No paired browsers.")
			return nil
		}
		for _, d := range list {
			fmt.Printf("%s  %-28s  paired %s\n", d.ID, d.Name, d.Created.Local().Format("2006-01-02 15:04"))
		}
		return nil
	}
	switch args[0] {
	case "revoke":
		if len(args) < 2 {
			return errors.New("usage: spareglass devices revoke ID")
		}
		if err := store.Remove(args[1]); err != nil {
			return err
		}
		fmt.Println("revoked", args[1])
	case "clear":
		if err := store.Clear(); err != nil {
			return err
		}
		fmt.Println("All browsers forgotten.")
	default:
		return fmt.Errorf("unknown devices subcommand %q", args[0])
	}
	return nil
}

func runConfig(args []string) error {
	if len(args) == 0 {
		return errors.New(`config needs a subcommand: path, show or init`)
	}
	switch args[0] {
	case "path":
		p, err := config.Path()
		if err != nil {
			return err
		}
		fmt.Println(p)
	case "show":
		cfg, _, err := config.Load()
		if err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(cfg)
	case "init":
		p, err := config.Init()
		if err != nil {
			return err
		}
		fmt.Println("wrote", p)
	default:
		return fmt.Errorf("unknown config subcommand %q", args[0])
	}
	return nil
}
