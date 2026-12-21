//go:build unix

package procutil

import (
	"os/exec"
	"syscall"
	"time"
)

// StopGroup sends SIGTERM to c's process group, then SIGKILL after grace.
func StopGroup(c *exec.Cmd, grace time.Duration) {
	stop(c, grace,
		func() { _ = syscall.Kill(-c.Process.Pid, syscall.SIGTERM) },
		func() { _ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL) })
}
