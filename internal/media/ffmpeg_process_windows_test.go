package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// fakeFFmpegEnv makes the test binary act as ffmpeg.exe behind a .cmd
// wrapper. Its value is the file the fake writes its process ID to.
const fakeFFmpegEnv = "SPAREGLASS_TEST_FAKE_FFMPEG"

func TestMain(m *testing.M) {
	if pidFile := os.Getenv(fakeFFmpegEnv); pidFile != "" {
		fakeFFmpeg(pidFile)
	}
	os.Exit(m.Run())
}

// fakeFFmpeg writes H.264 access units forever, like a capture.
func fakeFFmpeg(pidFile string) {
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	unit := append([]byte{0, 0, 0, 1, 9, 0xf0, 0, 0, 0, 1, 0x65, 0x88}, bytes.Repeat([]byte{0xff}, 64)...)
	for {
		if _, err := os.Stdout.Write(unit); err != nil {
			os.Exit(1)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// wrappedPipeline runs the fake ffmpeg through a .cmd file. ffmpegProcess
// opens the fake's process once a frame has arrived.
func wrappedPipeline(t *testing.T) (p *ffmpegPipeline, ffmpegProcess func() windows.Handle) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	wrapper := filepath.Join(dir, "ffmpeg.cmd")
	if err := os.WriteFile(wrapper, []byte("@echo off\r\ncall \""+exe+"\" %*\r\nexit /b %ERRORLEVEL%\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeFFmpegEnv, pidFile)
	return &ffmpegPipeline{path: wrapper, fps: 30}, func() windows.Handle {
		t.Helper()
		b, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 32)
		if err != nil {
			t.Fatal(err)
		}
		h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = windows.TerminateProcess(h, 1) // no-op unless the test failed
			_ = windows.CloseHandle(h)
		})
		return h
	}
}

func TestStoppingAWrappedFFmpegEndsItsDescendants(t *testing.T) {
	boom := errors.New("track write failed")
	tests := []struct {
		name string
		// stop ends the stream from the frame callback.
		stop func(p *ffmpegPipeline, cancel context.CancelFunc) error
		want error
	}{
		{"Close", func(p *ffmpegPipeline, _ context.CancelFunc) error { return p.Close() }, nil},
		{"context canceled", func(_ *ffmpegPipeline, cancel context.CancelFunc) error { cancel(); return nil }, nil},
		{"output error", func(*ffmpegPipeline, context.CancelFunc) error { return boom }, boom},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, ffmpegProcess := wrappedPipeline(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			started := make(chan struct{})
			stop := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				first := true
				done <- p.Run(ctx, func(EncodedFrame) error {
					if !first {
						return nil
					}
					first = false
					close(started)
					<-stop
					return tt.stop(p, cancel)
				})
			}()
			select {
			case <-started:
			case err := <-done:
				t.Fatalf("Run = %v before the first frame", err)
			case <-time.After(30 * time.Second):
				t.Fatal("no frame from the wrapped ffmpeg")
			}
			ffmpeg := ffmpegProcess()
			close(stop)
			select {
			case err := <-done:
				if !errors.Is(err, tt.want) {
					t.Errorf("Run = %v, want %v", err, tt.want)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("Run did not return")
			}
			if ev, err := windows.WaitForSingleObject(ffmpeg, 10_000); ev != windows.WAIT_OBJECT_0 {
				t.Errorf("ffmpeg is still running after Run returned (wait = %#x, %v)", ev, err)
			}
		})
	}
}
