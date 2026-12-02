package main

import (
	"fmt"
	"io"
	"time"
)

// A waiver accepts one fixable finding until it expires, for an advisory whose fix no
// upstream release ships yet. It changes only the counting: reports keep the finding.
type waiver struct {
	Advisory, Package, Version, Reason string
	Expires                            time.Time
}

var waivers = []waiver{
	{
		Advisory: "CVE-2026-140252", Package: "tar", Version: "7.5.22",
		Reason:  "npm 12.2.3, the newest npm, bundles tar 7.5.22; the fix is in tar 8.0.0, which no npm release ships yet. Remove when an npm release with tar >= 8.0.0 replaces imageNPMVersion in internal/box/image.go.",
		Expires: endOfDay("2026-12-31"),
	},
}

// Tests pin the clock so expiry checks do not depend on the real date.
var now = time.Now

// endOfDay returns the last instant of a UTC date, so a waiver holds through its whole last day.
func endOfDay(date string) time.Time {
	day, err := time.Parse(time.DateOnly, date)
	if err != nil {
		panic(err)
	}
	return day.AddDate(0, 0, 1).Add(-time.Nanosecond)
}

// waiverFor matches the advisory, package and installed version exactly, so a newer
// version or another package with the same advisory still counts as fixable.
func waiverFor(advisory, pkg, version string) *waiver {
	for i, w := range waivers {
		if w.Advisory == advisory && w.Package == pkg && w.Version == version {
			return &waivers[i]
		}
	}
	return nil
}

// waivedText adds "; N waived until DATE (ADVISORY)" per waiver to an image's count line.
func waivedText(waivedBy []*waiver) string {
	var text string
	for i := range waivers {
		n := 0
		for _, w := range waivedBy {
			if w == &waivers[i] {
				n++
			}
		}
		if n > 0 {
			text += fmt.Sprintf("; %d waived until %s (%s)", n, waivers[i].Expires.Format(time.DateOnly), waivers[i].Advisory)
		}
	}
	return text
}

// A waiver that no image needed may mean the fix shipped; name it so it gets removed.
func reportUnusedWaivers(results []result, output io.Writer) {
	used := make(map[*waiver]bool)
	for _, r := range results {
		for _, w := range r.waivedBy {
			used[w] = true
		}
	}
	for i, w := range waivers {
		if !used[&waivers[i]] {
			fmt.Fprintf(output, "Waiver for %s (%s %s) matched no finding; remove it from tools/imagevuln/waivers.go.\n", w.Advisory, w.Package, w.Version)
		}
	}
}
