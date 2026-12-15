package domain

import (
	"encoding/json"
	"strings"
	"testing"
)

func ptr[T any](v T) *T { return &v }

func TestParseSizeBytesSuffixB(t *testing.T) {
	tests := []struct {
		in   string
		want int64
	}{
		{"1B", 1}, {"1b", 1}, {"1KB", 1024}, {"500KB", 500 * 1024}, {"1MB", 1 << 20}, {"2MB", 2 << 20},
		{"1GB", 1 << 30}, {"0.5MB", 512 * 1024}, {"100", 100}, {" 3 KB ", 3072},
		{"", 0}, {"invalid", 0}, {"B", 0}, {"KB", 0},
	}
	for _, tt := range tests {
		if got := ParseSizeBytes(tt.in); got != tt.want {
			t.Errorf("ParseSizeBytes(%q) = %d, want %d", tt.in, got, tt.want)
		}
	}
}

func TestEffectiveLimitsDefaults(t *testing.T) {
	want := EffectiveLimits{100, 3072000, 100, 1000, 200}
	var nilRT *Realtime
	if got := nilRT.EffectiveLimits(); got != want {
		t.Fatalf("nil: %+v", got)
	}
	if got := (&Realtime{}).EffectiveLimits(); got != want {
		t.Fatalf("empty: %+v", got)
	}
	got := (&Realtime{Limits: RealtimeLimits{MessagesPerSecond: ptr(5), MaxPayload: ptr("1MB"), MaxConnections: ptr(-3)}}).EffectiveLimits()
	if got.MessagesPerSecond != 5 || got.MaxPayloadBytes != 1<<20 || got.MaxConnections != 200 {
		t.Fatalf("override: %+v", got)
	}
	if got := (&Realtime{Limits: RealtimeLimits{MaxPayload: ptr("junk")}}).EffectiveLimits(); got.MaxPayloadBytes != 3072000 {
		t.Fatalf("junk payload: %+v", got)
	}
}

func TestPublicChannelsEnabled(t *testing.T) {
	off := false
	var nilRT *Realtime
	if !nilRT.PublicChannelsEnabled() || !(&Realtime{}).PublicChannelsEnabled() {
		t.Fatal("default must be true")
	}
	if (&Realtime{PublicChannels: &off}).PublicChannelsEnabled() {
		t.Fatal("explicit false must win")
	}
}

func TestRealtimeEnabled(t *testing.T) {
	if (Table{}).RealtimeEnabled() || !(Table{Realtime: &TableRealtime{}}).RealtimeEnabled() {
		t.Fatal("RealtimeEnabled wrong")
	}
}

func TestTableRealtimeDashboardJSONRoundTrip(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		enabled bool
		old     string
		out     string
	}{
		{"on", `{"fields":[],"realtime":true}`, true, "", `"realtime":true`},
		{"old full", `{"fields":[],"realtime":{"old":"full"}}`, true, "full", `"realtime":{"old":"full"}`},
		{"absent", `{"fields":[]}`, false, "", ""},
		{"false", `{"fields":[],"realtime":false}`, false, "", `"realtime":false`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var tbl Table
			if err := json.Unmarshal([]byte(tc.in), &tbl); err != nil {
				t.Fatal(err)
			}
			if tbl.RealtimeEnabled() != tc.enabled {
				t.Fatalf("enabled = %v, want %v", tbl.RealtimeEnabled(), tc.enabled)
			}
			if tc.enabled && tbl.Realtime.Old != tc.old {
				t.Fatalf("old = %q, want %q", tbl.Realtime.Old, tc.old)
			}
			b, err := json.Marshal(tbl)
			if err != nil {
				t.Fatal(err)
			}
			if tc.out == "" {
				if strings.Contains(string(b), "realtime") {
					t.Fatalf("absent key re-emitted: %s", b)
				}
				return
			}
			if !strings.Contains(string(b), tc.out) {
				t.Fatalf("%s missing %s", b, tc.out)
			}
		})
	}
}
