package realtime

import (
	"strings"
	"testing"
)

func TestHostAllowlist(t *testing.T) {
	p, err := NewHostPolicy([]string{".instancez.app"}, []string{"Custom.Example.com"}, "")
	if err != nil {
		t.Fatal(err)
	}
	long := func(n int) string {
		return strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", n) + ".instancez.app"
	}
	long253, long254 := long(47), long(48)
	if len(long253) != 253 || len(long254) != 254 {
		t.Fatal(len(long253), len(long254))
	}
	cases := map[string]bool{
		"a.instancez.app":                          true,
		"A.InstanceZ.APP":                          true,
		"a.instancez.app.":                         true,
		"a.instancez.app:8443":                     true,
		"a.b.instancez.app":                        true,
		"custom.example.com":                       true,
		"instancez.app":                            false,
		".instancez.app":                           false,
		"evil-instancez.app":                       false,
		"instancez.app.evil.com":                   false,
		"other.example.com":                        false,
		"":                                         false,
		"a.instancez.app:":                         false,
		"a.instancez.app:abc":                      false,
		"a_b.instancez.app":                        false,
		"-a.instancez.app":                         false,
		"a-.instancez.app":                         false,
		"a..instancez.app":                         false,
		"a.instancez.app/x":                        false,
		"a@evil.com.instancez.app":                 false,
		"é.instancez.app":                          false,
		long253:                                    true,
		long254:                                    false,
		"a.instancez.app:0":                        false,
		"a.instancez.app:65536":                    false,
		"a.instancez.app:99999":                    false,
		"a.instancez.app:080":                      false,
		"a.instancez.app:65535":                    true,
		"\u212a.instancez.app":                     false,
		"a\u0130.instancez.app":                    false,
		"\uff41.instancez.app":                     false,
		"10.0.0.1.nip.io":                          false,
		"a.instancez.app\u00a0":                    false,
		strings.Repeat("a", 64) + ".instancez.app": false,
	}
	for h, want := range cases {
		if got := p.Allow(h); got != want {
			t.Errorf("Allow(%q)=%v want %v", h, got, want)
		}
	}
}

func TestHostPolicySingleAndEmpty(t *testing.T) {
	s, _ := NewHostPolicy(nil, nil, "proj.example.com")
	if !s.Allow("PROJ.example.com:80") || s.Allow("x.example.com") {
		t.Error("single host policy wrong")
	}
	if (HostPolicy{}).Allow("a.example.com") {
		t.Error("empty policy must deny")
	}
}

func TestHostPolicyNip(t *testing.T) {
	p, _ := NewHostPolicy([]string{"nip.io"}, nil, "")
	if !p.Allow("10.0.0.1.nip.io") {
		t.Error("matching suffix must allow")
	}
	q, _ := NewHostPolicy([]string{".instancez.app"}, nil, "")
	if q.Allow("10.0.0.1.nip.io") {
		t.Error("non-matching suffix must deny")
	}
}

func TestNewHostPolicy(t *testing.T) {
	for _, s := range []string{"", ".", ".1", "1", "127.0.0.1", "bad_x", "\u212a.app", ".-a.com"} {
		if _, err := NewHostPolicy([]string{s}, nil, ""); err == nil {
			t.Errorf("suffix %q must error", s)
		}
	}
	if _, err := NewHostPolicy(nil, []string{"::1"}, ""); err == nil {
		t.Error("exact IP must error")
	}
	if _, err := NewHostPolicy(nil, nil, "1.2.3.4"); err == nil {
		t.Error("single IP must error")
	}
	p, err := NewHostPolicy([]string{" .Instancez.App. ", "app"}, nil, "")
	if err != nil || !p.Allow("x.instancez.app") || !p.Allow("x.app") {
		t.Fatal(p, err)
	}
}

func TestHostRejectsIPLiterals(t *testing.T) {
	p, _ := NewHostPolicy([]string{"local"}, []string{"localhost"}, "")
	for _, h := range []string{"127.0.0.1", "169.254.169.254", "[::1]", "[::1]:80", "::1", "0x7f.1", "2130706433", "1.2.3.4:80", "metadata.google.internal.1", "fe80::1%eth0", "\u212a.example.com", "::ffff:127.0.0.1"} {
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

func TestOpenPolicyAllowsAnyValidHost(t *testing.T) {
	p := HostPolicy{Open: true}
	for h, want := range map[string]bool{
		"a.example.com":      true,
		"A.Example.com:8080": true,
		"localhost":          true,
		"127.0.0.1":          false,
		"[::1]":              false,
		"":                   false,
		"a_b.com":            false,
		"a/b.com":            false,
		"0x7f.1":             false,
	} {
		if got := p.Allow(h); got != want {
			t.Errorf("Open.Allow(%q) = %v, want %v", h, got, want)
		}
	}
	if (HostPolicy{}).Allow("a.example.com") {
		t.Error("zero policy must deny everything")
	}
}

func TestNormalizeServeHost(t *testing.T) {
	ok := map[string]string{
		"127.0.0.1":       "127.0.0.1",
		"127.0.0.1:54321": "127.0.0.1",
		"10.1.2.3:8080":   "10.1.2.3",
		"[::1]:8080":      "::1",
		"[::1]":           "::1",
		"::1":             "::1",
		"[FE80::1]:9":     "fe80::1",
		"LocalHost:8080":  "localhost",
		"App.Test.":       "app.test",
		"a.instancez.app": "a.instancez.app",
	}
	for in, want := range ok {
		if got, err := NormalizeServeHost(in); err != nil || got != want {
			t.Errorf("%q = %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{"", ":8080", "127.0.0.1:0", "127.0.0.1:99999", "127.0.0.1:abc", "[::1", "::1]:80", "a b", "héllo.test", "a..b", "-a.test", "a_b.test", "1.2.3", "[127.0.0.1]:80x", strings.Repeat("a", 254)}
	for _, in := range bad {
		if got, err := NormalizeServeHost(in); err == nil {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}

func TestNormalizeHostStillRejectsIPs(t *testing.T) {
	for _, in := range []string{"127.0.0.1", "[::1]:80", "10.0.0.1:8080"} {
		if _, err := NormalizeHost(in); err == nil {
			t.Errorf("strict NormalizeHost accepted %q", in)
		}
	}
}

func TestLooseHostPolicyAllowsIPs(t *testing.T) {
	p := HostPolicy{Open: true, Loose: true}
	for _, h := range []string{"127.0.0.1:80", "[::1]:80", "app.test"} {
		if !p.Allow(h) {
			t.Errorf("loose open policy rejected %q", h)
		}
	}
	if p.Allow("héllo.test") || p.Allow("") {
		t.Error("loose policy accepted garbage")
	}
	if (HostPolicy{Open: true}).Allow("127.0.0.1") {
		t.Error("strict policy must still reject IPs")
	}
}
