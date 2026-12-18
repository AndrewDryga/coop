// Package prose starts a sentence from a clause that may open with the product's name. The name
// is written co:op, all lower case, also at the start of a sentence, so the usual upper-casing of
// the first letter must leave it alone. It imports nothing, so any package can share it.
package prose

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Name is how every sentence writes the product.
const Name = "co:op"

// Start upper-cases the first letter of s so it can open a sentence, and leaves s as it is when it
// starts with co:op.
func Start(s string) string {
	if s == "" || strings.HasPrefix(s, Name) {
		return s
	}
	r, size := utf8.DecodeRuneInString(s)
	return string(unicode.ToUpper(r)) + s[size:]
}
