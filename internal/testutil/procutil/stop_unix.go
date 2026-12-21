//go:build unix

package procutil

import (
	"os/exec"
	"syscall"
	"time"
)

// StopGroup sends SIGTERM to c's process group, then SIGKILL after grace; c must not have been waited on.
func StopGroup(c *exec.Cmd, grace time.Duration) {
	pgid := -c.Process.Pid
	// Signal before Wait so an exited leader stays unreaped and its pgid can't be reused.
	_ = syscall.Kill(pgid, syscall.SIGTERM)
	c.WaitDelay = max(grace, time.Millisecond)
	done := make(chan struct{})
	go func() { _ = c.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(grace):
		_ = syscall.Kill(pgid, syscall.SIGKILL)
		<-done
	}
}
