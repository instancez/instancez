package procutil

import (
	"os/exec"
	"time"
)

// stop signals before waiting, so an exited child stays unreaped and its pid can't be reused.
func stop(c *exec.Cmd, grace time.Duration, term, kill func()) {
	term()
	c.WaitDelay = grace
	done := make(chan struct{})
	go func() { _ = c.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(grace):
		kill()
		<-done
	}
}
