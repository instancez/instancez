//go:build !unix

package procutil

import "os/exec"

// DieWithParent is a no-op without unix process groups.
func DieWithParent(*exec.Cmd) {}
