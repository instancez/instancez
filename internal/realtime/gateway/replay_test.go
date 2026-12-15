package gateway

import (
	"testing"
	"time"

	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/phx"
)

func bcOut(topic, joinRef, meta string) realtime.Outbound {
	m := realtime.Outbound{
		Event: "broadcast", Data: []byte(`{"event":"e","payload":{"k":1}}`),
		To: []realtime.Recipient{{Conn: "c1", Topic: topic, JoinRef: joinRef}},
	}
	if meta != "" {
		m.Meta = []byte(meta)
	}
	return m
}

func TestReplayDedupeWindow(t *testing.T) {
	const replayed, live = `{"id":"m1","replayed":true}`, `{"id":"m1"}`
	newConn := func(t *testing.T) (*fastRig, *Conn) {
		r := newRig(t, withClock())
		return r, r.conn("a.example.com", "c1", phx.V2, readGrant())
	}
	deliver := func(r *fastRig, ms ...realtime.Outbound) {
		r.h.apply("a.example.com", ms, nil)
	}

	t.Run("live copy of a replayed id is dropped", func(t *testing.T) {
		r, c := newConn(t)
		deliver(r, bcOut(room, "jr-c1", replayed), bcOut(room, "jr-c1", live))
		if n := len(c.frames()); n != 1 {
			t.Fatalf("frames = %d, want only the replay", n)
		}
	})
	t.Run("different id is delivered", func(t *testing.T) {
		r, c := newConn(t)
		deliver(r, bcOut(room, "jr-c1", replayed), bcOut(room, "jr-c1", `{"id":"m2"}`))
		if n := len(c.frames()); n != 2 {
			t.Fatalf("frames = %d", n)
		}
	})
	t.Run("live copy first then replay is not retro-dropped", func(t *testing.T) {
		r, c := newConn(t)
		deliver(r, bcOut(room, "jr-c1", live), bcOut(room, "jr-c1", replayed))
		if n := len(c.frames()); n != 2 {
			t.Fatalf("frames = %d", n)
		}
	})
	t.Run("window expires after 10s", func(t *testing.T) {
		r, c := newConn(t)
		deliver(r, bcOut(room, "jr-c1", replayed))
		r.e.clk.Advance(replayDedupeWindow + time.Second)
		deliver(r, bcOut(room, "jr-c1", live))
		if n := len(c.frames()); n != 2 {
			t.Fatalf("frames = %d, want live delivered after window", n)
		}
	})
	t.Run("still dropped inside the window", func(t *testing.T) {
		r, c := newConn(t)
		deliver(r, bcOut(room, "jr-c1", replayed))
		r.e.clk.Advance(replayDedupeWindow - time.Second)
		deliver(r, bcOut(room, "jr-c1", live))
		if n := len(c.frames()); n != 1 {
			t.Fatalf("frames = %d", n)
		}
	})
	t.Run("scoped per channel", func(t *testing.T) {
		r, c := newConn(t)
		c.setGrant("realtime:other", "jr-o", readGrant())
		deliver(r, bcOut(room, "jr-c1", replayed), bcOut("realtime:other", "jr-o", live))
		if n := len(c.frames()); n != 2 {
			t.Fatalf("frames = %d, other channel must not be deduped", n)
		}
	})
	t.Run("rejoin resets the window", func(t *testing.T) {
		r, c := newConn(t)
		deliver(r, bcOut(room, "jr-c1", replayed))
		c.setGrant(room, "jr-2", readGrant())
		deliver(r, bcOut(room, "jr-2", live))
		if n := len(c.frames()); n != 2 {
			t.Fatalf("frames = %d", n)
		}
	})
	t.Run("no meta, no id and unknown channel", func(t *testing.T) {
		r, c := newConn(t)
		deliver(r, bcOut(room, "jr-c1", replayed), bcOut(room, "jr-c1", ""), bcOut(room, "jr-c1", `{"x":1}`),
			bcOut(room, "jr-c1", `{"id":""}`), bcOut("realtime:gone", "j", live))
		if n := len(c.frames()); n != 5 {
			t.Fatalf("frames = %d", n)
		}
	})
	t.Run("repeated replays of one id do not grow the set", func(t *testing.T) {
		r, c := newConn(t)
		for range 50 {
			deliver(r, bcOut(room, "jr-c1", replayed))
		}
		c.chanMu.Lock()
		n := len(c.chans[room].replayed)
		c.chanMu.Unlock()
		if n != 1 {
			t.Fatalf("set size %d", n)
		}
	})
}
