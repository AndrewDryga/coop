package boxlimit

import (
	"strings"
	"testing"
)

func TestMemoryBytes(t *testing.T) {
	for in, want := range map[string]int64{
		"0": 0, ".0KiB": 0, "000.000 b": 0, "1.": 1, ".5 k": 512,
		" 1.5G ": 1536 << 20, "4GiB": 4 << 30, "4095p": 4095 << 50,
		".0009765625k": 1, "1.9b": 1,
		"4611686018427387903":                                  1<<62 - 1,
		"4095.999999999999999999999999p":                       1<<62 - 1,
		".00000000000000088817841970012523233890533447265625p": 1,
	} {
		if got, ok := MemoryBytes(in); !ok || got != want {
			t.Errorf("%q got %d, %t, want %d", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "1e6", ".9b", ".99999999999999999b", ".00000000000000088817841970012523233890533447265624p", ".0001k", "4096p", "4611686018427387904", "." + strings.Repeat("0", 350) + "1g", strings.Repeat("9", 400)} {
		if _, ok := MemoryBytes(in); ok {
			t.Errorf("accepted %q", in)
		}
	}
}

func TestValidCPUs(t *testing.T) {
	for _, in := range []string{"0", ".5", "1.", "00012.500", ".000000001", "9223372036.854775807"} {
		if !ValidCPUs(in) {
			t.Errorf("refused %q", in)
		}
	}
	for _, in := range []string{"", ".", "1.0000000000", "-1", "9223372036.854775808", "9223372037", strings.Repeat("9", 400)} {
		if ValidCPUs(in) {
			t.Errorf("accepted %q", in)
		}
	}
}
