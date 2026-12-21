//go:build !unix

package procutil

import (
	"os/exec"
	"time"
)

// StopGroup kills c; there are no process groups to signal.
func StopGroup(c *exec.Cmd, grace time.Duration) {
	stop(c, grace, func() { _ = c.Process.Kill() }, func() {})
}
