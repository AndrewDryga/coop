package ui

import (
	"slices"
	"testing"
)

func TestWrapLines(t *testing.T) {
	for _, tc := range []struct {
		text  string
		width int
		want  []string
	}{
		{" \t ", 2, []string{""}},
		{"αβγδεζθικ μ", 4, []string{"αβγδ", "εζθι", "κ μ"}},
		{"hi 01234567 end", 4, []string{"hi", "0123", "4567", "end"}},
		{"ab cd", 0, []string{"a", "b", "c", "d"}},
	} {
		if got := WrapLines(tc.text, tc.width); !slices.Equal(got, tc.want) {
			t.Errorf("WrapLines(%q, %d) = %q, want %q", tc.text, tc.width, got, tc.want)
		}
	}
}
