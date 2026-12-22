package preflight

import (
	"errors"
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestRealtimeGatewayCheck(t *testing.T) {
	count := func(n int, err error) func() (int, error) { return func() (int, error) { return n, err } }
	cases := []struct {
		name   string
		env    map[string]string
		live   func() (int, error)
		wantOK bool
		detail string
	}{
		{"remote url shown", map[string]string{"INSTANCEZ_REALTIME_GATEWAY_URL": "https://gw.x", "INSTANCEZ_REALTIME_GATEWAY_SECRET": "s"}, count(5, nil), true, "https://gw.x"},
		{"remote url without secret", map[string]string{"INSTANCEZ_REALTIME_GATEWAY_URL": "https://gw.x"}, count(5, nil), false, "no gateway secret"},
		{"remote url with blank secret", map[string]string{"INSTANCEZ_REALTIME_GATEWAY_URL": "https://gw.x", "INSTANCEZ_REALTIME_GATEWAY_SECRET": " "}, nil, false, "no gateway secret"},
		{"single in-process", nil, count(1, nil), true, "1 live"},
		{"zero gateways", nil, count(0, nil), true, "0 live"},
		{"many without secret", nil, count(2, nil), false, "2 in-process"},
		{"many with secret", map[string]string{"INSTANCEZ_REALTIME_GATEWAY_SECRET": "s"}, count(3, nil), true, "3 live"},
		{"no db", nil, nil, true, "in-process"},
		{"query error is not fatal", nil, count(0, errors.New("no such table")), true, "not readable"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := RealtimeGatewayCheck(env(c.env), c.live)()
			if r.OK != c.wantOK || !strings.Contains(r.Detail, c.detail) {
				t.Errorf("got %+v, want ok=%v detail containing %q", r, c.wantOK, c.detail)
			}
			if !r.OK && r.FixHint == "" {
				t.Error("failing check needs a hint")
			}
		})
	}
}
