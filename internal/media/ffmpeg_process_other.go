//go:build !windows

package media

import "os/exec"

func startFFmpeg(cmd *exec.Cmd) (release func(), err error) {
	return func() {}, cmd.Start()
}
