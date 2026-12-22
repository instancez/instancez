package gateway

import (
	"time"

	"github.com/instancez/instancez/internal/realtime"
)

const replayDedupeWindow = 10 * time.Second

type chanState struct {
	grant    realtime.Grant
	joinRef  string
	replayed map[string]time.Time
}

// dedupeReplay records replayed ids and reports whether a live copy of one is a duplicate.
func (c *Conn) dedupeReplay(topic string, meta msgMeta) (dup bool) {
	c.chanMu.Lock()
	defer c.chanMu.Unlock()
	cs, ok := c.chans[topic]
	if !ok {
		return false
	}
	now := c.hub.cfg.Now()
	if meta.Replayed {
		if cs.replayed == nil {
			cs.replayed = map[string]time.Time{}
		}
		cs.replayed[meta.ID] = now
		return false
	}
	at, seen := cs.replayed[meta.ID]
	if seen && now.Sub(at) >= replayDedupeWindow {
		delete(cs.replayed, meta.ID)
		return false
	}
	return seen
}

type expiredChan struct{ topic, joinRef string }

func chanType(private bool) string {
	if private {
		return "private"
	}
	return "public"
}

func (c *Conn) setGrant(topic, joinRef string, g realtime.Grant) {
	c.chanMu.Lock()
	if c.closing.Load() {
		c.chanMu.Unlock()
		return
	}
	if old, ok := c.chans[topic]; ok {
		c.hub.metrics.Gauge("instancez_realtime_channels", -1, chanType(old.grant.Private))
	}
	c.chans[topic] = &chanState{grant: g, joinRef: joinRef}
	c.noChanSince = time.Time{}
	c.hub.metrics.Gauge("instancez_realtime_channels", 1, chanType(g.Private))
	c.chanMu.Unlock()
	c.nudge()
}

// delGrant ignores a del whose join_ref is not the current join.
func (c *Conn) delGrant(topic, joinRef string) {
	c.chanMu.Lock()
	cur, ok := c.chans[topic]
	if ok && (joinRef == "" || cur.joinRef == joinRef) {
		c.removeLocked(topic, cur)
	}
	c.chanMu.Unlock()
	c.nudge()
}

func (c *Conn) removeLocked(topic string, cs *chanState) {
	delete(c.chans, topic)
	c.hub.metrics.Gauge("instancez_realtime_channels", -1, chanType(cs.grant.Private))
	if len(c.chans) == 0 {
		c.noChanSince = c.hub.cfg.Now()
	}
}

func (c *Conn) Grant(topic string) (realtime.Grant, bool) {
	c.chanMu.Lock()
	defer c.chanMu.Unlock()
	cs, ok := c.chans[topic]
	if !ok {
		return realtime.Grant{}, false
	}
	return cs.grant, true
}

func (c *Conn) setFanout(topic string, private bool, mode string) {
	c.chanMu.Lock()
	defer c.chanMu.Unlock()
	if cs, ok := c.chans[topic]; ok && cs.grant.Private == private {
		cs.grant.Fanout = mode
	}
}

func (c *Conn) listChannels() [][3]string {
	c.chanMu.Lock()
	defer c.chanMu.Unlock()
	out := make([][3]string, 0, len(c.chans))
	for topic, cs := range c.chans {
		out = append(out, [3]string{c.id, topic, cs.joinRef})
	}
	return out
}

func (c *Conn) releaseGrants() {
	c.chanMu.Lock()
	defer c.chanMu.Unlock()
	for topic, cs := range c.chans {
		delete(c.chans, topic)
		c.hub.metrics.Gauge("instancez_realtime_channels", -1, chanType(cs.grant.Private))
	}
}

// takeExpired removes grants whose exp has passed.
func (c *Conn) takeExpired(nowUnix int64) []expiredChan {
	c.chanMu.Lock()
	defer c.chanMu.Unlock()
	var out []expiredChan
	for topic, cs := range c.chans {
		if cs.grant.Exp > 0 && cs.grant.Exp <= nowUnix {
			out = append(out, expiredChan{topic, cs.joinRef})
			c.removeLocked(topic, cs)
		}
	}
	return out
}

// schedule returns the soonest grant expiry and when the conn went channel-less.
func (c *Conn) schedule() (nextExp time.Time, noChanSince time.Time) {
	c.chanMu.Lock()
	defer c.chanMu.Unlock()
	for _, cs := range c.chans {
		if e := cs.grant.Exp; e > 0 {
			if t := time.Unix(e, 0); nextExp.IsZero() || t.Before(nextExp) {
				nextExp = t
			}
		}
	}
	return nextExp, c.noChanSince
}
