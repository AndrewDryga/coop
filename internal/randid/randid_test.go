package randid

import (
	"regexp"
	"testing"
)

func TestHexIsLowercaseHexOfTheAskedLength(t *testing.T) {
	lowerHex := regexp.MustCompile(`^[0-9a-f]+$`)
	for _, n := range []int{4, 8, 16, 32} {
		if got := Hex(n); len(got) != 2*n || !lowerHex.MatchString(got) {
			t.Fatalf("Hex(%d) = %q", n, got)
		}
	}
	if first, second := Hex(16), Hex(16); first == second {
		t.Fatal("two identifiers came out the same")
	}
}

func TestIsHexTakesOnlyLowercaseHexOfThatSize(t *testing.T) {
	for value, want := range map[string]bool{
		"0123456789abcdef":  true,
		Hex(8):              true,
		"":                  false,
		"0123456789abcde":   false,
		"0123456789abcdef0": false,
		"0123456789abcdeF":  false,
		"01234567-9abcdef":  false,
		"0123456789abcde/":  false,
		"0123456789abcde:":  false,
		"0123456789abcde`":  false,
		"0123456789abcdeg":  false,
		"0123456789abcdé":   false,
		"0123456789abcd\n0": false,
		" 123456789abcdef":  false,
	} {
		if got := IsHex(value, 16); got != want {
			t.Errorf("IsHex(%q, 16) = %v, want %v", value, got, want)
		}
	}
	if !IsHex("", 0) {
		t.Error("an empty value is not 0 characters of hex")
	}
}
