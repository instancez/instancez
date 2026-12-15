package realtime

import (
	"testing"
	"time"
)

func TestConnIDRandom(t *testing.T) {
	seen := make(map[string]struct{}, 100000)
	for range 100000 {
		id := NewConnID()
		if len(id) != 22 {
			t.Fatalf("len %d", len(id))
		}
		if _, dup := seen[id]; dup {
			t.Fatal("duplicate conn id")
		}
		seen[id] = struct{}{}
	}
}

func TestNewBootIsTimeOrdered(t *testing.T) {
	a := NewBoot()
	time.Sleep(time.Millisecond)
	b := NewBoot()
	if a >= b || len(a) != len(b) {
		t.Fatalf("boots not ordered: %q %q", a, b)
	}
}
