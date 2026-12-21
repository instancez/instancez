//go:build unix && !linux

package procutil

import (
	"os/exec"
	"testing"
)

func TestDieWithParentSetsGroup(t *testing.T) {
	c := exec.Command("true")
	DieWithParent(c)
	if c.SysProcAttr == nil || !c.SysProcAttr.Setpgid {
		t.Fatalf("SysProcAttr = %+v, want Setpgid", c.SysProcAttr)
	}
}
