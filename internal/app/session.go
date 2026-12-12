package app

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/instancez/instancez/internal/domain"
)

type KeyKind string

const (
	KeyNone        KeyKind = ""
	KeyPublishable KeyKind = "publishable"
	KeySecret      KeyKind = "secret"
)

var (
	ErrNoCredentials   = errors.New("no credentials")
	ErrMalformedJWT    = errors.New("malformed jwt")
	ErrBadSignature    = errors.New("invalid jwt signature")
	ErrMissingSub      = errors.New("missing sub claim")
	ErrUnsupportedRole = errors.New("unsupported role")
)

type ExpiredError struct{ Ago time.Duration }

func (*ExpiredError) Error() string { return "token has expired" }

// KeyTier reads the env per call so a rotated key applies without a restart.
func KeyTier(key string) KeyKind {
	if key == "" {
		return KeyNone
	}
	if sk := os.Getenv("INSTANCEZ_SECRET_KEY"); sk != "" && constantTimeEqual(key, sk) {
		return KeySecret
	}
	if pk := os.Getenv("INSTANCEZ_PUBLISHABLE_KEY"); pk != "" && constantTimeEqual(key, pk) {
		return KeyPublishable
	}
	return KeyNone
}

func constantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// VerifySignedJWT resolves the signing key by the token's kid header, RSA or HMAC by alg.
func VerifySignedJWT(ctx context.Context, keys *JWTKeyManager, tokenStr string) (*jwt.Token, error) {
	return jwt.Parse(tokenStr, func(token *jwt.Token) (any, error) {
		kid, _ := token.Header["kid"].(string)
		key, err := keys.Get(ctx, kid)
		if err != nil {
			return nil, err
		}
		switch token.Method.(type) {
		case *jwt.SigningMethodRSA:
			if key.PublicKey == nil {
				return nil, fmt.Errorf("no RSA public key for kid %s", kid)
			}
			return key.PublicKey, nil
		case *jwt.SigningMethodHMAC:
			if len(key.Secret) == 0 {
				return nil, fmt.Errorf("no HMAC secret for kid %s", kid)
			}
			return key.Secret, nil
		default:
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
	},
		jwt.WithExpirationRequired(),
		jwt.WithValidMethods([]string{"RS256", "HS256"}),
		jwt.WithLeeway(JWTVerifyLeeway))
}

// ResolveSession maps an apikey and bearer token to a session; a bad JWT never falls back to anon.
func ResolveSession(ctx context.Context, keys *JWTKeyManager, apikey, bearer string) (domain.Session, jwt.MapClaims, error) {
	bearer = strings.TrimSpace(bearer)
	apiTier := KeyTier(apikey)
	if apiTier == KeySecret {
		return serviceRole(), nil, nil
	}
	if bearer == "" {
		if apiTier == KeyPublishable {
			return anon(), nil, nil
		}
		return domain.Session{}, nil, ErrNoCredentials
	}
	switch KeyTier(bearer) {
	case KeySecret:
		return serviceRole(), nil, nil
	case KeyPublishable:
		return anon(), nil, nil
	}

	token, err := VerifySignedJWT(ctx, keys, bearer)
	claims, _ := tokenClaims(token)
	if err != nil || !token.Valid {
		return domain.Session{}, claims, classifyJWTError(err, claims)
	}
	if claims == nil {
		return domain.Session{}, nil, ErrMalformedJWT
	}

	userID, _ := claims["sub"].(string)
	role, _ := claims["role"].(string)
	if role == "" {
		role = "anon"
	}
	if userID == "" && role != "anon" {
		return domain.Session{}, claims, ErrMissingSub
	}
	if role != "anon" && role != "authenticated" {
		return domain.Session{}, claims, ErrUnsupportedRole
	}
	email, _ := claims["email"].(string)
	return domain.Session{
		UserID:          userID,
		Role:            role,
		Email:           email,
		JWT:             bearer,
		IsAuthenticated: role != "anon",
	}, claims, nil
}

func serviceRole() domain.Session {
	return domain.Session{Role: "service_role", IsAuthenticated: true}
}

func anon() domain.Session { return domain.Session{Role: "anon"} }

func tokenClaims(token *jwt.Token) (jwt.MapClaims, bool) {
	if token == nil {
		return nil, false
	}
	c, ok := token.Claims.(jwt.MapClaims)
	return c, ok
}

func classifyJWTError(err error, claims jwt.MapClaims) error {
	switch {
	case errors.Is(err, jwt.ErrTokenExpired):
		ago := time.Duration(0)
		if exp, e := claims.GetExpirationTime(); e == nil && exp != nil {
			ago = time.Since(exp.Time)
		}
		return &ExpiredError{Ago: ago}
	case errors.Is(err, jwt.ErrTokenMalformed), errors.Is(err, jwt.ErrTokenRequiredClaimMissing):
		return ErrMalformedJWT
	default:
		return ErrBadSignature
	}
}
