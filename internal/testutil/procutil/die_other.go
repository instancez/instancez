//go:build !unix

// Package procutil holds helpers for test-spawned child processes.
package procutil

import "os/exec"

// DieWithParent is a no-op without unix process groups.
func DieWithParent(*exec.Cmd) {}
