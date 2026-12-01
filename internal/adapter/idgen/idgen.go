// Package idgen implements usecase.IDGenerator.
package idgen

import (
	"crypto/rand"
	"encoding/hex"
)

// Random generates random 128-bit IDs encoded as hex (32 characters).
// They are unguessable, so nobody can enumerate other people's files.
type Random struct{}

func (Random) NewID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // crypto/rand.Read never fails (Go 1.24+)
	return hex.EncodeToString(b)
}
