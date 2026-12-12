package realtime

import "testing"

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
