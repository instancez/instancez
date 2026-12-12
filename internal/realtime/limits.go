package realtime

import (
	"fmt"
	"strconv"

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
		v := getenv(name)
		if v == "" {
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return Caps{}, fmt.Errorf("%s: want a non-negative integer, got %q", name, v)
		}
		*dst = n
	}
	return c, nil
}

// Effective returns min(YAML limit, cap) and whether any cap lowered a value.
func Effective(l domain.EffectiveLimits, c Caps) (Limits, bool) {
	clamped := false
	clamp := func(v, cap int) int {
		if cap > 0 && v > cap {
			clamped = true
			return cap
		}
		return v
	}
	return Limits{
		MaxConnections:        clamp(l.MaxConnections, c.MaxConnections),
		MessagesPerSecond:     clamp(l.MessagesPerSecond, c.MessagesPerSecond),
		MaxPayload:            clamp(l.MaxPayloadBytes, c.MaxPayload),
		ChannelsPerConnection: clamp(l.ChannelsPerConnection, c.ChannelsPerConnection),
	}, clamped
}
