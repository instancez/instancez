package realtime

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestSettingsFromEnvDefaults(t *testing.T) {
	s, err := SettingsFromEnv(func(string) string { return "" })
	if err != nil || !s.Enabled || s.DBPoolMax != 8 || s.Caps != (Caps{}) {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestSettingsFromEnvValues(t *testing.T) {
	s, err := SettingsFromEnv(env(map[string]string{
		"INSTANCEZ_REALTIME_ENABLED": "false", "INSTANCEZ_REALTIME_DB_POOL_MAX": "1",
		"INSTANCEZ_REALTIME_CAP_MAX_PAYLOAD": "9",
	}))
	if err != nil || s.Enabled || s.DBPoolMax != 1 || s.Caps.MaxPayload != 9 {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestSettingsFromEnvRejects(t *testing.T) {
	for _, bad := range []string{"0", "-1", "abc", " ", "1.5", "99999999999999999999"} {
		_, err := SettingsFromEnv(env(map[string]string{"INSTANCEZ_REALTIME_DB_POOL_MAX": bad}))
		if err == nil || !strings.Contains(err.Error(), "INSTANCEZ_REALTIME_DB_POOL_MAX") {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if _, err := SettingsFromEnv(env(map[string]string{"INSTANCEZ_REALTIME_ENABLED": "maybe"})); err == nil {
		t.Error("enabled garbage")
	}
	if _, err := SettingsFromEnv(env(map[string]string{"INSTANCEZ_REALTIME_CAP_MAX_PAYLOAD": "-1"})); err == nil {
		t.Error("bad cap")
	}
}

func TestEnvIntBounds(t *testing.T) {
	g := env(map[string]string{"N": "5"})
	if n, err := envInt(g, "N", 1, 5); err != nil || n != 5 {
		t.Fatalf("at min: %d %v", n, err)
	}
	if _, err := envInt(g, "N", 1, 6); err == nil || !strings.Contains(err.Error(), "want an integer >= 6") {
		t.Fatalf("below min: %v", err)
	}
	if n, err := envInt(g, "UNSET", 7, 1); err != nil || n != 7 {
		t.Fatalf("default: %d %v", n, err)
	}
}

func TestEnvDur(t *testing.T) {
	g := func(v string) func(string) string { return env(map[string]string{"D": v}) }
	if d, err := envDur(g("30s"), "D", time.Second, time.Second); err != nil || d != 30*time.Second {
		t.Fatalf("%v %v", d, err)
	}
	if d, err := envDur(g(""), "D", 5*time.Second, time.Second); err != nil || d != 5*time.Second {
		t.Fatalf("default %v %v", d, err)
	}
	for _, bad := range []string{"abc", "30", "0s", "-5s", "500ms", "99999999999999999999h"} {
		if _, err := envDur(g(bad), "D", time.Second, time.Second); err == nil || !strings.Contains(err.Error(), "such as 30s") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}
