package realtime

import (
	"strings"
	"testing"
)

func TestHostAllowlist(t *testing.T) {
	p := HostPolicy{Suffixes: []string{".instancez.app"}, Exact: []string{"Custom.Example.com"}}
	long254 := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 62) + ".instancez.app"
	cases := map[string]bool{
		"a.instancez.app":          true,
		"A.InstanceZ.APP":          true,
		"a.instancez.app.":         true,
		"a.instancez.app:8443":     true,
		"a.b.instancez.app":        true,
		"custom.example.com":       true,
		"instancez.app":            false,
		".instancez.app":           false,
		"evil-instancez.app":       false,
		"instancez.app.evil.com":   false,
		"other.example.com":        false,
		"":                         false,
		"a.instancez.app:":         false,
		"a.instancez.app:abc":      false,
		"a_b.instancez.app":        false,
		"-a.instancez.app":         false,
		"a-.instancez.app":         false,
		"a..instancez.app":         false,
		"a.instancez.app/x":        false,
		"a@evil.com.instancez.app": false,
		"é.instancez.app":          false,
		long254:                    false,
		strings.Repeat("a", 64) + ".instancez.app": false,
	}
	for h, want := range cases {
		if got := p.Allow(h); got != want {
			t.Errorf("Allow(%q)=%v want %v", h, got, want)
		}
	}
}

func TestHostPolicySingleAndEmpty(t *testing.T) {
	s := HostPolicy{Single: "proj.example.com"}
	if !s.Allow("PROJ.example.com:80") || s.Allow("x.example.com") {
		t.Error("single host policy wrong")
	}
	if (HostPolicy{}).Allow("a.example.com") {
		t.Error("empty policy must deny")
	}
	if (HostPolicy{Suffixes: []string{""}}).Allow("a.example.com") {
		t.Error("empty suffix must not match")
	}
}

func TestHostRejectsIPLiterals(t *testing.T) {
	p := HostPolicy{Suffixes: []string{".1", ".0", ".local", "1"}, Exact: []string{"127.0.0.1", "::1", "localhost"}}
	for _, h := range []string{"127.0.0.1", "169.254.169.254", "[::1]", "[::1]:80", "::1", "0x7f.1", "2130706433", "1.2.3.4:80", "metadata.google.internal.1", "fe80::1%eth0", "::ffff:127.0.0.1"} {
		if p.Allow(h) {
			t.Errorf("%q must be rejected", h)
		}
		if _, err := NormalizeHost(h); err == nil {
			t.Errorf("NormalizeHost(%q) must error", h)
		}
	}
}

func TestNormalizeHost(t *testing.T) {
	for in, want := range map[string]string{"API.Example.COM:8443": "api.example.com", "a.b.": "a.b", "xn--caf-dma.example": "xn--caf-dma.example", "localhost": "localhost"} {
		if got, err := NormalizeHost(in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
}
