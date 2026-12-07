//go:build unix

package main

import (
	"os/exec"
	"syscall"
)

// prepareCmd starts yt-dlp in its own process group so that canceling a job
// also kills the ffmpeg and deno processes it spawned.
func prepareCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // negative pid = whole group
	}
}
