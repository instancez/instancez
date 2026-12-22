//go:build linux

package procutil

import (
	"os/exec"
	"syscall"
)

// DieWithParent makes c get SIGKILL when the test binary exits, in its own process group.
func DieWithParent(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}
