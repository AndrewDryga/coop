package ui

import (
	"os"
	"strings"
	"testing"
	"time"
	"unicode"
)

// Every "how long ago" Coop prints is one a person says out loud, in one wording: a credential's
// age, a saved model list, a fork's last activity. A seconds-old commit is "just now", never
// git's "0 seconds ago".
func TestAgoReadsAloud(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		at   time.Time
		want string
	}{
		{now.Add(-30 * time.Second), "just now"},
		{now.Add(time.Minute), "just now"}, // a clock running ahead is not "in the future"
		{now.Add(-90 * time.Second), "a minute ago"},
		{now.Add(-7 * time.Minute), "7 minutes ago"},
		{now.Add(-100 * time.Minute), "an hour ago"},
		{now.Add(-7 * time.Hour), "7 hours ago"},
		{now.Add(-30 * time.Hour), "yesterday"},
		{now.Add(-19 * 24 * time.Hour), "19 days ago"},
	} {
		if got := Ago(tc.at); got != tc.want {
			t.Errorf("Ago(%s) = %q, want %q", tc.at.Format(time.RFC3339), got, tc.want)
		}
	}
}

// A time a person plans around reads as a date and a clock time in the reader's zone, with the
// zone named, and with the year only when it is another one.
func TestDayAndTimeReadsInTheReadersZone(t *testing.T) {
	cst := time.FixedZone("CST", -6*60*60)
	now := time.Date(2026, 11, 28, 9, 0, 0, 0, cst)
	for _, tc := range []struct {
		at   time.Time
		want string
	}{
		{time.Date(2026, 12, 1, 14, 8, 0, 0, time.UTC), "Tue Dec 1 at 08:08 CST"},
		{time.Date(2026, 12, 1, 3, 30, 0, 0, time.UTC), "Mon Nov 30 at 21:30 CST"}, // the reader's day, not UTC's
		{time.Date(2026, 11, 28, 16, 3, 59, 0, cst), "Sat Nov 28 at 16:03 CST"},
		{time.Date(2027, 1, 1, 6, 0, 0, 0, time.UTC), "Fri Jan 1, 2027 at 00:00 CST"},
		{time.Date(2027, 1, 1, 5, 59, 0, 0, time.UTC), "Thu Dec 31 at 23:59 CST"}, // still this year for the reader
	} {
		if got := DayAndTime(now, tc.at); got != tc.want {
			t.Errorf("DayAndTime(%s) = %q, want %q", tc.at.Format(time.RFC3339), got, tc.want)
		}
	}
	if got := DayAndTime(now.UTC(), time.Date(2026, 12, 1, 14, 8, 0, 0, cst)); got != "Tue Dec 1 at 20:08 UTC" {
		t.Errorf("DayAndTime for a reader on UTC = %q", got)
	}
}

// A box chooses the names SafeInline prints, so a character that can act on the terminal, break the
// line or hide inside a name comes out as its code, and ordinary text stays as it is.
func TestSafeInline(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"plain text", "web/app.go", "web/app.go"},
		{"accents, composed and combining", "café naïve e\u0301", "café naïve e\u0301"},
		{"CJK and Hangul", "日本語 한국어", "日本語 한국어"},
		{"emoji, variation selector, skin tone, flag and keycap", "🙂 ❤\uFE0F 👍🏽 🇺🇦 1\uFE0F\u20E3", "🙂 ❤\uFE0F 👍🏽 🇺🇦 1\uFE0F\u20E3"},
		{"invalid UTF-8", "a\xffb", "a\uFFFDb"},
		{"escape sequence", "x\x1b[2Jy", `x\u001B[2Jy`},
		{"new line and carriage return", "a\nb\rc", `a\u000Ab\u000Dc`},
		{"C1 control and DEL", "a\u009B2Jb\x7f", `a\u009B2Jb\u007F`},
		{"direction marks, overrides and isolates", "\u061C\u200E\u200F\u202A\u202E\u2066\u2069", `\u061C\u200E\u200F\u202A\u202E\u2066\u2069`},
		{"zero-width space", "w\u200Beb", `w\u200Beb`},
		{"zero-width non-joiner, which Persian words also use", "a\u200Cb", `a\u200Cb`},
		{"zero-width joiner inside a family emoji", "👨\u200D👩\u200D👧", `👨\u200D👩\u200D👧`},
		{"byte-order mark", "\uFEFFweb", `\uFEFFweb`},
		{"soft hyphen", "we\u00ADb", `we\u00ADb`},
		{"tag character", "web\U000E0041", `web\U000E0041`},
		{"England's flag, made of tag characters", "🏴\U000E0067\U000E0062\U000E0065\U000E006E\U000E0067\U000E007F", `🏴\U000E0067\U000E0062\U000E0065\U000E006E\U000E0067\U000E007F`},
		{"unassigned tag-block code point", "web\U000E0000", `web\U000E0000`},
		{"line separator", "a\u2028b", `a\u2028b`},
		{"paragraph separator", "a\u2029b", `a\u2029b`},
		{"Hangul filler", "w\u1160eb", `w\u1160eb`},
		{"combining grapheme joiner", "w\u034Feb", `w\u034Feb`},
		{"variation selector after an ASCII letter", "w\uFE0Feb", `w\uFE0Feb`},
		{"variation selector at the start", "\uFE0Eweb", `\uFE0Eweb`},
		{"ideographic variation selector after a kanji", "葛\U000E0100", "葛\U000E0100"},
	} {
		if got := SafeInline(tc.in); got != tc.want {
			t.Errorf("%s: SafeInline(%+q) = %+q, want %+q", tc.name, tc.in, got, tc.want)
		}
	}
	// Every character of the escaped classes, not only the ones above, comes out as printable ASCII.
	for _, table := range []*unicode.RangeTable{unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Other_Default_Ignorable_Code_Point} {
		for _, r16 := range table.R16 {
			for r := rune(r16.Lo); r <= rune(r16.Hi); r += rune(r16.Stride) {
				assertPrintableASCII(t, r)
			}
		}
		for _, r32 := range table.R32 {
			for r := rune(r32.Lo); r <= rune(r32.Hi); r += rune(r32.Stride) {
				assertPrintableASCII(t, r)
			}
		}
	}
}

func assertPrintableASCII(t *testing.T, r rune) {
	t.Helper()
	if got := SafeInline(string(r)); strings.IndexFunc(got, func(c rune) bool { return c < ' ' || c > '~' }) >= 0 {
		t.Errorf("SafeInline(%U) = %+q, want printable ASCII", r, got)
	}
}

func TestColorWrappersContainInput(t *testing.T) {
	// Whether or not colors are enabled, the wrapped text must survive.
	for _, fn := range []func(string) string{Bold, Dim, Green, Red} {
		if !strings.Contains(fn("hello"), "hello") {
			t.Errorf("color wrapper dropped its input: %q", fn("hello"))
		}
	}
}

func TestIsTerminalOnRegularFile(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "f")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if IsTerminal(f) {
		t.Error("a regular file must not be reported as a terminal")
	}
}

// /dev/null is a character device but not a tty — the old ModeCharDevice check
// wrongly called it a terminal, which made docker -it fail.
func TestIsTerminalOnDevNull(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Skip("no /dev/null")
	}
	defer f.Close()
	if IsTerminal(f) {
		t.Error("/dev/null must not be reported as a terminal")
	}
}

func TestIsTerminalNil(t *testing.T) {
	if IsTerminal(nil) {
		t.Error("nil file must not be a terminal")
	}
}

func TestPaletteLink(t *testing.T) {
	on := Palette{on: true}
	if got, want := on.Link("file:///a/b", "id"), "\x1b]8;;file:///a/b\x1b\\id\x1b]8;;\x1b\\"; got != want {
		t.Errorf("Link(on) = %q, want %q", got, want)
	}
	// A pipe (color off) and an empty uri both fall back to plain text — no escapes.
	if got := (Palette{on: false}).Link("file:///a/b", "id"); got != "id" {
		t.Errorf("Link(off) = %q, want plain %q", got, "id")
	}
	if got := on.Link("", "id"); got != "id" {
		t.Errorf("Link(empty uri) = %q, want plain %q", got, "id")
	}
}

func TestDurationReadsAsElapsedTime(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0:                                    "0s",
		400 * time.Millisecond:               "0s",
		6*time.Second + 600*time.Millisecond: "7s",
		90 * time.Second:                     "1m 30s",
		2 * time.Minute:                      "2m",
		59*time.Minute + 59*time.Second:      "59m 59s",
		time.Hour:                            "1h",
		72*time.Minute + 5*time.Second:       "1h 12m",
		26*time.Hour + 29*time.Second:        "26h",
		-time.Second:                         "0s",
	} {
		if got := Duration(d); got != want {
			t.Errorf("Duration(%s) = %q, want %q", d, got, want)
		}
	}
}
