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
	if n, err := EnvInt(g, "N", 1, 5); err != nil || n != 5 {
		t.Fatalf("at min: %d %v", n, err)
	}
	if _, err := EnvInt(g, "N", 1, 6); err == nil || !strings.Contains(err.Error(), "want an integer >= 6") {
		t.Fatalf("below min: %v", err)
	}
	if n, err := EnvInt(g, "UNSET", 7, 1); err != nil || n != 7 {
		t.Fatalf("default: %d %v", n, err)
	}
}

func TestEnvDur(t *testing.T) {
	g := func(v string) func(string) string { return env(map[string]string{"D": v}) }
	if d, err := EnvDur(g("30s"), "D", time.Second, time.Second); err != nil || d != 30*time.Second {
		t.Fatalf("%v %v", d, err)
	}
	if d, err := EnvDur(g(""), "D", 5*time.Second, time.Second); err != nil || d != 5*time.Second {
		t.Fatalf("default %v %v", d, err)
	}
	for _, bad := range []string{"abc", "30", "0s", "-5s", "500ms", "99999999999999999999h"} {
		if _, err := EnvDur(g(bad), "D", time.Second, time.Second); err == nil || !strings.Contains(err.Error(), "such as 30s") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestSettingsDispatchDefaults(t *testing.T) {
	s, err := SettingsFromEnv(env(nil))
	if err != nil || !s.DispatchAsync || s.DispatchQueue != 4096 || s.DispatchTimeout != 3*time.Second {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestSettingsDispatchMode(t *testing.T) {
	lambda := "AWS_LAMBDA_FUNCTION_NAME"
	cases := []struct {
		name string
		env  map[string]string
		want bool
	}{
		{"lambda defaults to sync", map[string]string{lambda: "fn"}, false},
		{"lambda with async", map[string]string{lambda: "fn", "INSTANCEZ_REALTIME_DISPATCH_MODE": "async"}, true},
		{"explicit sync", map[string]string{"INSTANCEZ_REALTIME_DISPATCH_MODE": "sync"}, false},
	}
	for _, tc := range cases {
		s, err := SettingsFromEnv(env(tc.env))
		if err != nil || s.DispatchAsync != tc.want {
			t.Errorf("%s: %+v %v", tc.name, s, err)
		}
	}
	for _, bad := range []string{"SYNC", "Async", "fast", " "} {
		if _, err := SettingsFromEnv(env(map[string]string{"INSTANCEZ_REALTIME_DISPATCH_MODE": bad})); err == nil {
			t.Errorf("mode %q accepted", bad)
		}
	}
}

func TestSettingsDispatchQueueAndTimeout(t *testing.T) {
	s, err := SettingsFromEnv(env(map[string]string{"INSTANCEZ_REALTIME_DISPATCH_QUEUE": "1", "INSTANCEZ_REALTIME_DISPATCH_TIMEOUT": "100ms"}))
	if err != nil || s.DispatchQueue != 1 || s.DispatchTimeout != 100*time.Millisecond {
		t.Fatalf("%+v %v", s, err)
	}
	for k, vs := range map[string][]string{
		"INSTANCEZ_REALTIME_DISPATCH_QUEUE":   {"0", "-1", "x"},
		"INSTANCEZ_REALTIME_DISPATCH_TIMEOUT": {"50ms", "0s", "-1s", "3"},
	} {
		for _, v := range vs {
			if _, err := SettingsFromEnv(env(map[string]string{k: v})); err == nil || !strings.Contains(err.Error(), k) {
				t.Errorf("%s=%q: %v", k, v, err)
			}
		}
	}
}

func TestSettingsLeaseSweepCacheDefaults(t *testing.T) {
	s, err := SettingsFromEnv(func(string) string { return "" })
	if err != nil || s.LeaseTTL != 30*time.Second || s.SweepEvery != 15*time.Second || s.BindingCacheTTL != 5*time.Second {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestSettingsLeaseSweepCacheBounds(t *testing.T) {
	cases := []struct {
		name, val string
		ok        bool
	}{
		{"INSTANCEZ_REALTIME_LEASE_TTL", "15s", false},
		{"INSTANCEZ_REALTIME_LEASE_TTL", "16s", true},
		{"INSTANCEZ_REALTIME_LEASE_TTL", "90", false},
		{"INSTANCEZ_REALTIME_SWEEP_INTERVAL", "0s", false},
		{"INSTANCEZ_REALTIME_SWEEP_INTERVAL", "-5s", false},
		{"INSTANCEZ_REALTIME_SWEEP_INTERVAL", "1s", true},
		{"INSTANCEZ_REALTIME_BINDING_CACHE_TTL", "0", false},
		{"INSTANCEZ_REALTIME_BINDING_CACHE_TTL", "0s", false},
		{"INSTANCEZ_REALTIME_BINDING_CACHE_TTL", "1ms", true},
	}
	for _, c := range cases {
		_, err := SettingsFromEnv(env(map[string]string{c.name: c.val}))
		if c.ok != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.name)) {
			t.Errorf("%s=%q: %v", c.name, c.val, err)
		}
	}
}

func TestGatewaySettingsDefaults(t *testing.T) {
	g, err := GatewaySettingsFromEnv(func(string) string { return "" })
	if err != nil || g != (GatewaySettings{HeartbeatTimeout: time.Minute, IdleTimeout: 10 * time.Minute, OutboundQueue: 1024}) {
		t.Fatalf("%+v %v", g, err)
	}
	s, err := SettingsFromEnv(func(string) string { return "" })
	if err != nil || s.Gateway != g {
		t.Fatalf("SettingsFromEnv gateway %+v %v", s.Gateway, err)
	}
}

func TestGatewaySettingsBounds(t *testing.T) {
	cases := []struct {
		key, val string
		ok       bool
	}{
		{"INSTANCEZ_GATEWAY_HEARTBEAT_TIMEOUT", "29s", false},
		{"INSTANCEZ_GATEWAY_HEARTBEAT_TIMEOUT", "30s", true},
		{"INSTANCEZ_GATEWAY_HEARTBEAT_TIMEOUT", "0", false},
		{"INSTANCEZ_GATEWAY_HEARTBEAT_TIMEOUT", "abc", false},
		{"INSTANCEZ_GATEWAY_IDLE_TIMEOUT", "0s", false},
		{"INSTANCEZ_GATEWAY_IDLE_TIMEOUT", "-5s", false},
		{"INSTANCEZ_GATEWAY_IDLE_TIMEOUT", "1s", true},
		{"INSTANCEZ_GATEWAY_OUTBOUND_QUEUE", "15", false},
		{"INSTANCEZ_GATEWAY_OUTBOUND_QUEUE", "16", true},
		{"INSTANCEZ_GATEWAY_OUTBOUND_QUEUE", "-1", false},
		{"INSTANCEZ_GATEWAY_OUTBOUND_QUEUE", "1.5", false},
	}
	for _, c := range cases {
		_, err := GatewaySettingsFromEnv(env(map[string]string{c.key: c.val}))
		if (err == nil) != c.ok {
			t.Errorf("%s=%s: err=%v, want ok=%v", c.key, c.val, err, c.ok)
		}
		if err != nil && !strings.Contains(err.Error(), c.key) {
			t.Errorf("%s=%s: error %q does not name the variable", c.key, c.val, err)
		}
	}
}

func TestGatewaySettingsValues(t *testing.T) {
	g, err := GatewaySettingsFromEnv(env(map[string]string{
		"INSTANCEZ_GATEWAY_HEARTBEAT_TIMEOUT": "45s", "INSTANCEZ_GATEWAY_IDLE_TIMEOUT": "2m", "INSTANCEZ_GATEWAY_OUTBOUND_QUEUE": "64",
	}))
	if err != nil || g != (GatewaySettings{45 * time.Second, 2 * time.Minute, 64}) {
		t.Fatalf("%+v %v", g, err)
	}
}

func TestSettingsDispatchBatch(t *testing.T) {
	s, err := SettingsFromEnv(env(nil))
	if err != nil || s.DispatchBatch != 500 {
		t.Fatalf("default: %+v %v", s, err)
	}
	s, err = SettingsFromEnv(env(map[string]string{"INSTANCEZ_REALTIME_DISPATCH_BATCH": "1"}))
	if err != nil || s.DispatchBatch != 1 {
		t.Fatalf("%+v %v", s, err)
	}
	for _, v := range []string{"0", "-1", "x", "99999999999999999999"} {
		if _, err := SettingsFromEnv(env(map[string]string{"INSTANCEZ_REALTIME_DISPATCH_BATCH": v})); err == nil || !strings.Contains(err.Error(), "INSTANCEZ_REALTIME_DISPATCH_BATCH") {
			t.Fatalf("%q: err %v", v, err)
		}
	}
}

func TestSettingsGatewayEnv(t *testing.T) {
	const (
		urlErr    = `INSTANCEZ_REALTIME_GATEWAY_URL: want an http(s) URL, got "ftp://x"`
		secretErr = "INSTANCEZ_REALTIME_GATEWAY_URL needs INSTANCEZ_REALTIME_GATEWAY_SECRET: without it the gateway cannot reach this server"
	)
	cases := []struct {
		name    string
		env     map[string]string
		want    Settings
		wantErr string
	}{
		{"unset", nil, Settings{}, ""},
		{"url and secrets", map[string]string{
			"INSTANCEZ_REALTIME_GATEWAY_URL": "  http://gw:4001 ", "INSTANCEZ_REALTIME_GATEWAY_SECRET": "s", "INSTANCEZ_REALTIME_GATEWAY_SECRET_PREVIOUS": "p",
		}, Settings{GatewayURL: "http://gw:4001", GatewaySecret: "s", GatewaySecretPrevious: "p"}, ""},
		{"advertise trims slashes", map[string]string{"INSTANCEZ_REALTIME_ADVERTISE_URL": "http://me:1//"}, Settings{AdvertiseURL: "http://me:1"}, ""},
		{"bad scheme", map[string]string{"INSTANCEZ_REALTIME_GATEWAY_URL": "ftp://x", "INSTANCEZ_REALTIME_GATEWAY_SECRET": "s"}, Settings{}, urlErr},
		{"no host", map[string]string{"INSTANCEZ_REALTIME_GATEWAY_URL": "gw:4001", "INSTANCEZ_REALTIME_GATEWAY_SECRET": "s"}, Settings{}, "want an http(s) URL"},
		{"no secret", map[string]string{"INSTANCEZ_REALTIME_GATEWAY_URL": "http://gw:4001"}, Settings{}, secretErr},
		{"blank secret", map[string]string{"INSTANCEZ_REALTIME_GATEWAY_URL": "http://gw:4001", "INSTANCEZ_REALTIME_GATEWAY_SECRET": "  "}, Settings{}, secretErr},
		{"disabled skips validation", map[string]string{"INSTANCEZ_REALTIME_ENABLED": "false", "INSTANCEZ_REALTIME_GATEWAY_URL": "ftp://x"}, Settings{GatewayURL: "ftp://x"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := SettingsFromEnv(env(tc.env))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if s.GatewayURL != tc.want.GatewayURL || s.GatewaySecret != tc.want.GatewaySecret ||
				s.GatewaySecretPrevious != tc.want.GatewaySecretPrevious || s.AdvertiseURL != tc.want.AdvertiseURL {
				t.Fatalf("got %+v, want %+v", s, tc.want)
			}
		})
	}
}

func TestSweepModeFollowsLambda(t *testing.T) {
	s, err := SettingsFromEnv(env(map[string]string{"AWS_LAMBDA_FUNCTION_NAME": "fn"}))
	if err != nil || !s.Lambda || s.DispatchAsync {
		t.Fatalf("lambda: %+v %v", s, err)
	}
	s, err = SettingsFromEnv(env(nil))
	if err != nil || s.Lambda || !s.DispatchAsync {
		t.Fatalf("server: %+v %v", s, err)
	}
}
