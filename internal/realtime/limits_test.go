package realtime

import (
	"testing"

	"github.com/instancez/instancez/internal/domain"
)

func TestRealtimeCapsClamp(t *testing.T) {
	yaml := domain.EffectiveLimits{MessagesPerSecond: 100, MaxPayloadBytes: 3072000, ChannelsPerConnection: 100, MaxConnections: 200}

	got, clamped := Effective(yaml, Caps{})
	want := Limits{MaxConnections: 200, MessagesPerSecond: 100, MaxPayload: 3072000, ChannelsPerConnection: 100}
	if got != want || clamped {
		t.Fatalf("unset caps: %+v %v", got, clamped)
	}
	got, clamped = Effective(yaml, Caps{MessagesPerSecond: 10, MaxConnections: 50})
	if got.MessagesPerSecond != 10 || got.MaxConnections != 50 || got.MaxPayload != 3072000 || !clamped {
		t.Fatalf("below: %+v %v", got, clamped)
	}
	got, clamped = Effective(yaml, Caps{MessagesPerSecond: 1000, MaxPayload: 3072000})
	if got != want || clamped {
		t.Fatalf("above/equal keeps yaml: %+v %v", got, clamped)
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
