//go:build !linux

// Package procutil holds helpers for test-spawned child processes.
package procutil

import "os/exec"

// DieWithParent is a no-op off linux.
func DieWithParent(*exec.Cmd) {}
