//go:build linux

package procutil

import (
	"os/exec"
	"testing"
)

func TestDieWithParentSetsPdeathsigAndGroup(t *testing.T) {
	c := exec.Command("true")
	DieWithParent(c)
	if c.SysProcAttr == nil || !c.SysProcAttr.Setpgid || c.SysProcAttr.Pdeathsig == 0 {
		t.Fatalf("SysProcAttr = %+v, want Setpgid and Pdeathsig set", c.SysProcAttr)
	}
}
