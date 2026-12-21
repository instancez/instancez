//go:build unix && !linux

// Package procutil holds helpers for test-spawned child processes.
package procutil

import (
	"os/exec"
	"syscall"
)

// DieWithParent puts c in its own process group; Pdeathsig is linux-only.
func DieWithParent(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
