//go:build unix

package procutil

import (
	"bufio"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// startGroup runs script, which must print the pid of a background sleep, and returns that pid.
func startGroup(t *testing.T, script string) (*exec.Cmd, int) {
	t.Helper()
	c := exec.Command("sh", "-c", script)
	DieWithParent(c)
	out, err := c.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	return c, pid
}

func gone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("grandchild %d survived StopGroup", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStopGroupTermsWholeGroup(t *testing.T) {
	c, sleeper := startGroup(t, `sleep 60 & echo $!; wait`)
	start := time.Now()
	StopGroup(c, 10*time.Second)
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("took %v, want SIGTERM to stop the group", took)
	}
	gone(t, sleeper)
}

func TestStopGroupKillsWholeGroupAfterGrace(t *testing.T) {
	c, sleeper := startGroup(t, `trap "" TERM; sleep 60 & echo $!; wait`)
	start := time.Now()
	StopGroup(c, 300*time.Millisecond)
	if took := time.Since(start); took < 300*time.Millisecond || took > 5*time.Second {
		t.Fatalf("took %v, want SIGKILL right after the 300ms grace", took)
	}
	gone(t, sleeper)
}
