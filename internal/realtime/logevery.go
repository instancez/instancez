package realtime

import (
	"sync/atomic"
	"time"
)

// LogEvery reports true for at most one caller per gap and records the time in last.
func LogEvery(last *atomic.Int64, gap time.Duration) bool {
	now := time.Now().UnixNano()
	l := last.Load()
	return now-l >= int64(gap) && last.CompareAndSwap(l, now)
}
