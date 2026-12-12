package realtime

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
)

func DeriveHostSecret(master, host string) (string, error) {
	if master == "" {
		return "", errors.New("master secret is empty")
	}
	h, err := NormalizeHost(host)
	if err != nil {
		return "", err
	}
	m := hmac.New(sha256.New, []byte(master))
	m.Write([]byte(h))
	return hex.EncodeToString(m.Sum(nil)), nil
}
