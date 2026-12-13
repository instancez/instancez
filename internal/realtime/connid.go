package realtime

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"time"
)

func NewConnID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// NewBoot is time-ordered so serve can tell a newer gateway boot from a late event of an older one.
func NewBoot() string { return fmt.Sprintf("%016x%s", time.Now().UnixNano(), NewConnID()) }
