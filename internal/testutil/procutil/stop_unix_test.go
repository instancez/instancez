//go:build unix

package procutil

import (
	"bufio"
	"os/exec"
	"testing"
	"time"
)

func TestStopGroupTermsQuickly(t *testing.T) {
	c := exec.Command("sleep", "60")
	DieWithParent(c)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	StopGroup(c, 10*time.Second)
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("took %v, want SIGTERM to stop sleep", took)
	}
}

func TestStopGroupKillsAfterGrace(t *testing.T) {
	c := exec.Command("sh", "-c", `trap "" TERM; echo ready; sleep 60 & wait`)
	DieWithParent(c)
	out, err := c.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(out).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	StopGroup(c, 300*time.Millisecond)
	if took := time.Since(start); took < 300*time.Millisecond || took > 5*time.Second {
		t.Fatalf("took %v, want SIGKILL right after the 300ms grace", took)
	}
}
