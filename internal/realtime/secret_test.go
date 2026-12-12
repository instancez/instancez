package realtime

import (
	"encoding/json"
	"os"
	"testing"
)

func TestDeriveHostSecretVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/realtime_secret_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vs []struct{ Master, Host, Secret string }
	if err := json.Unmarshal(raw, &vs); err != nil {
		t.Fatal(err)
	}
	if len(vs) < 6 {
		t.Fatalf("want >=6 vectors, got %d", len(vs))
	}
	for _, v := range vs {
		got, err := DeriveHostSecret(v.Master, v.Host)
		if err != nil || got != v.Secret {
			t.Errorf("%q %q: got %q err %v want %q", v.Master, v.Host, got, err, v.Secret)
		}
	}
}

func TestDeriveHostSecretErrors(t *testing.T) {
	for _, c := range [][2]string{{"", "a.com"}, {"m", ""}, {"m", "127.0.0.1"}, {"m", "bad_host.com"}, {"m", "\u212a.instancez.app"}, {"m", "a.b:0"}} {
		if s, err := DeriveHostSecret(c[0], c[1]); err == nil || s != "" {
			t.Errorf("%v: want error, got %q", c, s)
		}
	}
}
