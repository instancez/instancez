package realtime

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLogEveryGate(t *testing.T) {
	var last atomic.Int64
	if !LogEvery(&last, time.Hour) {
		t.Fatal("first call must log")
	}
	if LogEvery(&last, time.Hour) {
		t.Fatal("second call inside the gap must not log")
	}
	if !LogEvery(&last, 0) {
		t.Fatal("zero gap always logs")
	}
}

func TestLogEveryOneWinnerUnderContention(t *testing.T) {
	var last, wins atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if LogEvery(&last, time.Hour) {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d winners, want 1", wins.Load())
	}
}
