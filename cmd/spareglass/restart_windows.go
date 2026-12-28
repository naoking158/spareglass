//go:build windows

package main

import (
	"os"
	"os/exec"
)

// restart starts the binary at exe with this process's arguments in the
// same console, and returns so this process can exit. Windows cannot replace
// a running process's image the way exec does elsewhere.
func restart(exe string) error {
	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = os.Environ()
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
