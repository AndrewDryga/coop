// Package boxlimit parses the resource limits shared by host settings,
// project settings and the box runtimes.
package boxlimit

import (
	"regexp"
	"strconv"
	"strings"
)

var (
	memoryForm = regexp.MustCompile(`(?i)^(\d+(?:\.\d*)?|\.\d+) ?(?:([kmgtp])(?:i?b)?|b)?$`)
	cpuForm    = regexp.MustCompile(`^(\d+(\.\d{0,9})?|\.\d{1,9})$`)
)

// MemoryBytes reads --memory with binary units, retaining the range used by
// gate scratch sizing and Apple admission. A positive fraction must never
// turn into a zero-byte (unlimited) setting when converted to whole bytes.
func MemoryBytes(value string) (int64, bool) {
	m := memoryForm.FindStringSubmatch(strings.TrimSpace(value))
	if m == nil {
		return 0, false
	}
	shift := 0
	if m[2] != "" {
		shift = 10 * (1 + strings.Index("kmgtp", strings.ToLower(m[2])))
	}
	whole, fraction, _ := strings.Cut(m[1], ".")
	n, err := strconv.ParseUint("0"+whole, 10, 62-shift)
	if err != nil {
		return 0, false
	}
	// One byte is exactly 1/2^shift of a unit. Its decimal expansion
	// ends after at most shift digits. Work backwards in whole bytes
	// to avoid rounding across either boundary with floating point.
	var part int64
	for i := min(len(fraction), shift) - 1; i >= 0; i-- {
		part = (int64(fraction[i]-'0')<<shift + part) / 10
	}
	size := int64(n)<<shift + part
	if size == 0 && strings.Trim(m[1], "0.") != "" {
		return 0, false
	}
	return size, true
}

// ValidCPUs checks that --cpus fits a signed count of billionths of a CPU.
func ValidCPUs(value string) bool {
	_, ok := NanoCPUs(value)
	return ok
}

// NanoCPUs converts --cpus to the units Docker reports on inspection.
// Parsing the decimal digits directly keeps the last digit at the boundary.
func NanoCPUs(value string) (int64, bool) {
	if !cpuForm.MatchString(value) {
		return 0, false
	}
	whole, fraction, _ := strings.Cut(value, ".")
	n, err := strconv.ParseInt(whole+fraction+"000000000"[len(fraction):], 10, 64)
	return n, err == nil
}

// LayerSize accepts only Docker's size option, never other driver settings.
// Pass whole page-aligned byte counts through the client's floating-point
// size parser without rounding a tiny quota down to an unlimited one.
func LayerSize(option string) (int64, bool) {
	value, ok := strings.CutPrefix(option, "size=")
	if !ok || value != strings.TrimSpace(value) || strings.ContainsAny(value, " .") {
		return 0, false
	}
	n, ok := MemoryBytes(value)
	if !ok || n <= 0 || n > 1<<53 || n%4096 != 0 {
		return 0, false
	}
	return n, true
}
