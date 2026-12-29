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

var waivers = npmTar("2027-01-28",
	"CVE-2026-140118", "CVE-2026-140119",
	"CVE-2026-140229", "CVE-2026-140230", "CVE-2026-140231",
	"CVE-2026-140234", "CVE-2026-140235", "CVE-2026-140236", "CVE-2026-140238",
	"CVE-2026-140239", "CVE-2026-140240", "CVE-2026-140241",
	"CVE-2026-140244", "CVE-2026-140245", "CVE-2026-140246", "CVE-2026-140247",
	"CVE-2026-140248", "CVE-2026-140249", "CVE-2026-140250", "CVE-2026-140251",
	"CVE-2026-140252",
)

// npmTar waives the remaining advisories after updating npm's tar to 7.5.24.
// Their fixes require tar 8.x, which breaks npm 12.2.3. npm extracts packages inside the
// box, where a package's install scripts already run with the same rights.
// Extended by four weeks on 2026-12-28: npm 12.2.3 was still the newest release and tar 7.5.24
// the newest tar 7. Look for a fixed npm again before extending further.
func npmTar(expires string, advisories ...string) []waiver {
	list := make([]waiver, len(advisories))
	for i, advisory := range advisories {
		list[i] = waiver{
			Advisory: advisory, Package: "tar", Version: "7.5.24",
			Reason:  "npm 12.2.3 needs tar 7. Remove with the tar pin in internal/box/image.go when npm ships a fixed version.",
			Expires: endOfDay(expires),
		}
	}
	return list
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

// waivedText adds "; N waived until DATE (PACKAGE VERSION)" for each package version and expiry.
func waivedText(waivedBy []*waiver) string {
	var groups []string
	counts := make(map[string]int)
	for _, w := range waivedBy {
		group := fmt.Sprintf("until %s (%s %s)", w.Expires.Format(time.DateOnly), w.Package, w.Version)
		if counts[group] == 0 {
			groups = append(groups, group)
		}
		counts[group]++
	}
	var text string
	for _, group := range groups {
		text += fmt.Sprintf("; %d waived %s", counts[group], group)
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
