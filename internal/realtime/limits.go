package realtime

import (
	"github.com/instancez/instancez/internal/domain"
)

// Caps are operator ceilings on YAML limits; 0 means no cap.
type Caps struct {
	MaxConnections, MessagesPerSecond, MaxPayload, ChannelsPerConnection int
}

func CapsFromEnv(getenv func(string) string) (Caps, error) {
	var c Caps
	for name, dst := range map[string]*int{
		"INSTANCEZ_REALTIME_CAP_MAX_CONNECTIONS":         &c.MaxConnections,
		"INSTANCEZ_REALTIME_CAP_MESSAGES_PER_SECOND":     &c.MessagesPerSecond,
		"INSTANCEZ_REALTIME_CAP_MAX_PAYLOAD":             &c.MaxPayload,
		"INSTANCEZ_REALTIME_CAP_CHANNELS_PER_CONNECTION": &c.ChannelsPerConnection,
	} {
		n, err := EnvInt(getenv, name, 0, 0)
		if err != nil {
			return Caps{}, err
		}
		*dst = n
	}
	return c, nil
}

// Effective takes the YAML value up to the cap, else the cap, else the default.
func Effective(r *domain.Realtime, c Caps) (Limits, bool) {
	var set domain.RealtimeLimits
	if r != nil {
		set = r.Limits
	}
	d := r.EffectiveLimits()
	clamped := false
	pick := func(v, limit int, explicit bool) int {
		switch {
		case limit <= 0:
			return v
		case !explicit:
			return limit
		case v > limit:
			clamped = true
			return limit
		}
		return v
	}
	positive := func(p *int) bool { return p != nil && *p > 0 }
	return Limits{
		MaxConnections:        pick(d.MaxConnections, c.MaxConnections, positive(set.MaxConnections)),
		MessagesPerSecond:     pick(d.MessagesPerSecond, c.MessagesPerSecond, positive(set.MessagesPerSecond)),
		MaxPayload:            pick(d.MaxPayloadBytes, c.MaxPayload, set.MaxPayload != nil && domain.ParseSizeBytes(*set.MaxPayload) > 0),
		ChannelsPerConnection: pick(d.ChannelsPerConnection, c.ChannelsPerConnection, positive(set.ChannelsPerConnection)),
	}, clamped
}
