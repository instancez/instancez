//go:build unix

package procutil

import (
	"bufio"
	"bytes"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"sync"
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
	t.Cleanup(func() {
		if t.Failed() {
			_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
		}
	})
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

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestStopGroupBoundsPipeHeldOutsideGroup(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("needs setsid")
	}
	var out lockedBuffer
	c := exec.Command("sh", "-c", `setsid sleep 60 & echo $!; wait`)
	DieWithParent(c)
	c.Stdout = &out
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	escapee := 0
	deadline := time.Now().Add(5 * time.Second)
	for {
		if pid, err := strconv.Atoi(strings.TrimSpace(out.String())); err == nil && escapee == 0 {
			escapee = pid
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
		}
		if escapee != 0 {
			if pg, err := syscall.Getpgid(escapee); err == nil && pg == escapee {
				break
			}
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
			t.Fatalf("escapee never left the group, output %q", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	StopGroup(c, 300*time.Millisecond)
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("took %v, want WaitDelay to stop waiting on the held pipe", took)
	}
}
