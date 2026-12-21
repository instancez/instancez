package procutil

import (
	"os/exec"
	"time"
)

func stop(c *exec.Cmd, grace time.Duration, term, kill func()) {
	done := make(chan struct{})
	go func() { _ = c.Wait(); close(done) }()
	term()
	select {
	case <-done:
	case <-time.After(grace):
		kill()
		<-done
	}
}
