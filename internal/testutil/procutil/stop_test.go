package procutil

import (
	"os/exec"
	"testing"
	"time"
)

func TestStopSkipsKillWhenTermWorks(t *testing.T) {
	c := helperCmd(t)
	killed := false
	stop(c, 10*time.Second, func() { _ = c.Process.Kill() }, func() { killed = true })
	if killed {
		t.Fatal("kill ran although term stopped the process")
	}
}

func TestStopKillsAfterGrace(t *testing.T) {
	c := helperCmd(t)
	start := time.Now()
	stop(c, 200*time.Millisecond, func() {}, func() { _ = c.Process.Kill() })
	if took := time.Since(start); took < 200*time.Millisecond || took > 5*time.Second {
		t.Fatalf("took %v, want kill right after the 200ms grace", took)
	}
}

// helperCmd starts this test binary as a long sleeper, which exists on every OS.
func helperCmd(t *testing.T) *exec.Cmd {
	t.Helper()
	c := exec.Command(testExe(t), "-test.run=^TestHelperSleep$")
	c.Env = append(c.Environ(), "PROCUTIL_HELPER=1")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	return c
}
