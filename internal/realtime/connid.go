package realtime

import (
	"crypto/rand"
	"encoding/base64"
)

func NewConnID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}
