//go:build !unix

package procutil

import (
	"os/exec"
	"time"
)

// StopGroup kills c, which must not have been waited on; there are no process groups to signal.
func StopGroup(c *exec.Cmd, grace time.Duration) {
	stop(c, grace, func() { _ = c.Process.Kill() }, func() {})
}
