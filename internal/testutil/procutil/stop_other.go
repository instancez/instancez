//go:build !unix

package procutil

import (
	"os/exec"
	"time"
)

// StopGroup kills c, which must not have been waited on; there are no process groups to signal.
func StopGroup(c *exec.Cmd, grace time.Duration) {
	_ = c.Process.Kill()
	c.WaitDelay = max(grace, time.Millisecond)
	_ = c.Wait()
}
