package app

import (
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func sessionToken(t *testing.T, priv *rsa.PrivateKey, kid string, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = kid
	s, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestKeyTier(t *testing.T) {
	t.Setenv("INSTANCEZ_SECRET_KEY", "inz_secret_a")
	t.Setenv("INSTANCEZ_PUBLISHABLE_KEY", "inz_publishable_a")
	cases := map[string]KeyKind{
		"inz_secret_a": KeySecret, "inz_publishable_a": KeyPublishable,
		"": KeyNone, "  ": KeyNone, "inz_secret_": KeyNone, "other": KeyNone,
	}
	for in, want := range cases {
		if got := KeyTier(in); got != want {
			t.Errorf("KeyTier(%q)=%q want %q", in, got, want)
		}
	}
	t.Setenv("INSTANCEZ_SECRET_KEY", "")
	t.Setenv("INSTANCEZ_PUBLISHABLE_KEY", "")
	if KeyTier("") != KeyNone || KeyTier("inz_secret_a") != KeyNone {
		t.Error("unset env must classify nothing")
	}
}

func TestResolveSessionTable(t *testing.T) {
	t.Setenv("INSTANCEZ_SECRET_KEY", "inz_secret_a")
	t.Setenv("INSTANCEZ_PUBLISHABLE_KEY", "inz_publishable_a")
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := NewInMemoryJWTKeyManager("k1", priv)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	exp := time.Now().Add(time.Hour).Unix()
	mk := func(c jwt.MapClaims) string { return sessionToken(t, priv, "k1", c) }
	const sub = "11111111-2222-3333-4444-555555555555"
	authed := mk(jwt.MapClaims{"sub": sub, "role": "authenticated", "email": "u@e.com", "exp": exp})
	expired := mk(jwt.MapClaims{"sub": sub, "role": "authenticated", "exp": time.Now().Add(-time.Hour).Unix()})
	noExp := mk(jwt.MapClaims{"sub": sub, "role": "authenticated"})

	tests := []struct {
		name, apikey, bearer string
		role, uid            string
		wantErr              error
	}{
		{"publishable no bearer", "inz_publishable_a", "", "anon", "", nil},
		{"secret no bearer", "inz_secret_a", "", "service_role", "", nil},
		{"secret apikey wins over bearer", "inz_secret_a", authed, "service_role", "", nil},
		{"publishable as bearer", "inz_publishable_a", "inz_publishable_a", "anon", "", nil},
		{"secret as bearer", "inz_publishable_a", "inz_secret_a", "service_role", "", nil},
		{"jwt authenticated", "inz_publishable_a", authed, "authenticated", sub, nil},
		{"jwt anon role no sub", "inz_publishable_a", mk(jwt.MapClaims{"role": "anon", "exp": exp}), "anon", "", nil},
		{"jwt no role defaults anon", "inz_publishable_a", mk(jwt.MapClaims{"sub": sub, "exp": exp}), "anon", sub, nil},
		{"no credentials", "", "", "", "", ErrNoCredentials},
		{"bad apikey no bearer", "nope", "", "", "", ErrNoCredentials},
		{"blank both", "  ", "", "", "", ErrNoCredentials},
		{"whitespace bearer not trimmed", "inz_publishable_a", "  ", "", "", ErrMalformedJWT},
		{"padded secret bearer not trimmed", "inz_publishable_a", " inz_secret_a", "", "", ErrMalformedJWT},
		{"garbage token", "inz_publishable_a", "not-a-jwt", "", "", ErrMalformedJWT},
		{"bearer prefix inside token", "inz_publishable_a", "Bearer " + authed, "", "", ErrMalformedJWT},
		{"bad signature", "inz_publishable_a", sessionToken(t, other, "k1", jwt.MapClaims{"sub": sub, "role": "authenticated", "exp": exp}), "", "", ErrBadSignature},
		{"unknown kid", "inz_publishable_a", sessionToken(t, priv, "nope", jwt.MapClaims{"sub": sub, "role": "authenticated", "exp": exp}), "", "", ErrBadSignature},
		{"missing exp", "inz_publishable_a", noExp, "", "", ErrMissingClaims},
		{"authenticated no sub", "inz_publishable_a", mk(jwt.MapClaims{"role": "authenticated", "exp": exp}), "", "", ErrMissingSub},
		{"service_role jwt", "inz_publishable_a", mk(jwt.MapClaims{"sub": sub, "role": "service_role", "exp": exp}), "", "", ErrUnsupportedRole},
		{"unknown role jwt", "inz_publishable_a", mk(jwt.MapClaims{"sub": sub, "role": "postgres", "exp": exp}), "", "", ErrUnsupportedRole},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, claims, err := ResolveSession(t.Context(), keys, tc.apikey, tc.bearer)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err=%v want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if s.Role != tc.role || s.UserID != tc.uid {
				t.Fatalf("session=%+v want role=%s uid=%s", s, tc.role, tc.uid)
			}
			if s.IsAuthenticated != (tc.role != "anon") {
				t.Fatalf("IsAuthenticated=%v for %s", s.IsAuthenticated, tc.role)
			}
			if tc.bearer == authed && tc.apikey != "inz_secret_a" {
				if claims["email"] != "u@e.com" || s.Email != "u@e.com" || s.JWT != authed {
					t.Fatalf("claims/email/jwt not carried: %+v %v", s, claims)
				}
			}
		})
	}

	t.Run("expired", func(t *testing.T) {
		_, _, err := ResolveSession(t.Context(), keys, "inz_publishable_a", expired)
		var ee *ExpiredError
		if !errors.As(err, &ee) {
			t.Fatalf("err=%v want *ExpiredError", err)
		}
		if ee.Ago < time.Second || ee.Error() != "token has expired" {
			t.Fatalf("Ago=%v msg=%q", ee.Ago, ee.Error())
		}
	})
}
