package ui

import "testing"

func TestPadRight(t *testing.T) {
	if got := PadRight("ab", 5); got != "ab   " {
		t.Errorf("PadRight = %q, want %q", got, "ab   ")
	}
	// Already at/over width → unchanged (never truncates).
	if got := PadRight("abcde", 3); got != "abcde" {
		t.Errorf("over-width PadRight = %q, want unchanged", got)
	}
	// Pads by RUNES: "ab…" is 3 runes (5 bytes) — to width 5 it gets 2 spaces, not 0.
	if got := PadRight("ab…", 5); got != "ab…  " {
		t.Errorf("multibyte PadRight = %q, want 2 trailing spaces", got)
	}
}
