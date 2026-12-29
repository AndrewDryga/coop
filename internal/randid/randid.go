// Package randid makes random identifiers and checks their form. crypto/rand.Read never fails on the
// systems coop builds for: since Go 1.24 it stops the program instead of returning an error, so
// nothing here returns one, and no caller needs an error branch that cannot run.
package randid

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
)

// Hex is n random bytes as lowercase hex, 2n characters.
func Hex(n int) string {
	return hex.EncodeToString(Bytes(n))
}

// Bytes is n random bytes.
func Bytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// IsHex reports whether value is exactly size lowercase hex characters, the form Hex and a digest
// written in hex have.
func IsHex(value string, size int) bool {
	return len(value) == size && strings.Trim(value, "0123456789abcdef") == ""
}
