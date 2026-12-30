package realtime

import (
	"testing"

	"github.com/instancez/instancez/internal/domain"
)

func TestEffectiveLimits(t *testing.T) {
	n := func(v int) *int { return &v }
	str := func(v string) *string { return &v }
	set := func(l domain.RealtimeLimits) *domain.Realtime { return &domain.Realtime{Limits: l} }
	defaults := Limits{MaxConnections: 200, MessagesPerSecond: 100, MaxPayload: 3072000, ChannelsPerConnection: 100}
	pro := Caps{MaxConnections: 1000, MessagesPerSecond: 500, MaxPayload: 3072000, ChannelsPerConnection: 100}
	free := Caps{MaxConnections: 200, MessagesPerSecond: 100, MaxPayload: 256 << 10, ChannelsPerConnection: 100}

	cases := []struct {
		name    string
		yaml    *domain.Realtime
		caps    Caps
		want    Limits
		clamped bool
	}{
		{"no realtime block, no caps", nil, Caps{}, defaults, false},
		{"empty limits, no caps", set(domain.RealtimeLimits{}), Caps{}, defaults, false},
		{"unset takes the pro cap", nil, pro, Limits{1000, 500, 3072000, 100}, false},
		{"unset takes a cap below the default silently", nil, free, Limits{200, 100, 256 << 10, 100}, false},
		{"yaml below the cap wins", set(domain.RealtimeLimits{MaxConnections: n(50), MessagesPerSecond: n(10), MaxPayload: str("1KB"), ChannelsPerConnection: n(5)}), pro, Limits{50, 10, 1024, 5}, false},
		{"yaml equal to the cap is not clamped", set(domain.RealtimeLimits{MaxConnections: n(1000)}), pro, Limits{1000, 500, 3072000, 100}, false},
		{"yaml above the cap is clamped", set(domain.RealtimeLimits{MaxConnections: n(5000)}), pro, Limits{1000, 500, 3072000, 100}, true},
		{"yaml without caps is kept", set(domain.RealtimeLimits{MaxConnections: n(5000)}), Caps{}, Limits{5000, 100, 3072000, 100}, false},
		{"zero and negative count as unset", set(domain.RealtimeLimits{MaxConnections: n(0), MessagesPerSecond: n(-1), MaxPayload: str("junk")}), pro, Limits{1000, 500, 3072000, 100}, false},
		{"one cap leaves the rest at their defaults", nil, Caps{MaxConnections: 500}, Limits{500, 100, 3072000, 100}, false},
	}
	for _, c := range cases {
		got, clamped := Effective(c.yaml, c.caps)
		if got != c.want || clamped != c.clamped {
			t.Errorf("%s: got %+v clamped=%v, want %+v clamped=%v", c.name, got, clamped, c.want, c.clamped)
		}
	}
}

func TestCapsFromEnv(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	c, err := CapsFromEnv(env(map[string]string{
		"INSTANCEZ_REALTIME_CAP_MAX_CONNECTIONS": "5", "INSTANCEZ_REALTIME_CAP_MESSAGES_PER_SECOND": "7",
		"INSTANCEZ_REALTIME_CAP_MAX_PAYLOAD": "1000", "INSTANCEZ_REALTIME_CAP_CHANNELS_PER_CONNECTION": "3"}))
	if err != nil || c != (Caps{5, 7, 1000, 3}) {
		t.Fatalf("%+v %v", c, err)
	}
	if c, err := CapsFromEnv(env(nil)); err != nil || c != (Caps{}) {
		t.Fatalf("unset: %+v %v", c, err)
	}
	for _, bad := range []string{"abc", "-1", "1.5", "99999999999999999999", " "} {
		if _, err := CapsFromEnv(env(map[string]string{"INSTANCEZ_REALTIME_CAP_MAX_PAYLOAD": bad})); err == nil {
			t.Errorf("%q must error", bad)
		}
	}
}
