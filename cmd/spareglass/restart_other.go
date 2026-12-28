//go:build !windows

package main

import (
	"os"
	"syscall"
)

// restart replaces this process with the binary at exe, keeping its
// arguments, terminal and process ID (so macOS keeps attributing Screen
// Recording to the same terminal app).
func restart(exe string) error {
	return syscall.Exec(exe, os.Args, os.Environ())
}
