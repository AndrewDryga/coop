package prose

import "testing"

func TestStart(t *testing.T) {
	for in, want := range map[string]string{
		"":                      "",
		"the box stopped":       "The box stopped",
		"co:op could not start": "co:op could not start",
		"co:op's notes":         "co:op's notes",
		"élan":                  "Élan",
	} {
		if got := Start(in); got != want {
			t.Errorf("Start(%q) = %q, want %q", in, got, want)
		}
	}
}
