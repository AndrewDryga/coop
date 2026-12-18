package cli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/ui"
)

func TestUpdateCheckDue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-check")
	now := time.Now()
	if !updateCheckDue(path, now) {
		t.Error("no gate file yet — the first check is due")
	}
	touchUpdateCheck(path)
	if updateCheckDue(path, now) {
		t.Error("just tried — not due again at once")
	}
	// A run that exits before GitHub answers caches nothing: the check is tried again after the
	// backoff, not a day later.
	if !updateCheckDue(path, now.Add(updateAttemptBackoff+time.Minute)) {
		t.Error("an attempt that never finished must be retried after the backoff")
	}
	cacheLatest(path, "v9.9.9")
	if updateCheckDue(path, now.Add(updateAttemptBackoff+time.Minute)) {
		t.Error("a finished fetch closes the day")
	}
	if !updateCheckDue(path, now.Add(25*time.Hour)) {
		t.Error("a day later — due again")
	}
}

// touchUpdateCheck marks an attempt without losing the previously cached tag, so a
// short-lived run can still print yesterday's fetched answer.
func TestTouchKeepsCachedTag(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-check")
	cacheLatest(path, "v9.9.9")
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	touchUpdateCheck(path)
	if updateCheckDue(path, time.Now()) {
		t.Error("touch must refresh the day gate")
	}
	if got := cachedLatest(path); got != "v9.9.9" {
		t.Errorf("touch must keep the cached tag, got %q", got)
	}
}

func TestCacheLatestRoundtrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-check")
	if got := cachedLatest(path); got != "" {
		t.Errorf("missing cache reads empty, got %q", got)
	}
	cacheLatest(path, "v3.1.0")
	if got := cachedLatest(path); got != "v3.1.0" {
		t.Errorf("cachedLatest = %q, want v3.1.0", got)
	}
}

func TestCompareReleaseVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want releaseRelation
	}{
		{"2.10.1", "3.0.0", releaseBehind},
		{"9.9.0", "10.0.0", releaseBehind}, // numeric, not lexicographic
		{"3.0.0", "3.0.0", releaseEqual},
		{"3.1.0", "3.0.9", releaseAhead},
		{"3.0", "3.0.1", releaseInvalid},
		{"3.0.x", "4.0.0", releaseInvalid},
	}
	for _, c := range cases {
		if got := compareReleaseVersions(c.a, c.b); got != c.want {
			t.Errorf("compareReleaseVersions(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestReleaseVersion(t *testing.T) {
	for v, want := range map[string]bool{
		"2.10.1":                    true,
		"v3.0.0":                    true,
		"dev":                       false,
		"  dev  ":                   false,
		"(devel)":                   false,
		"":                          false,
		"2.10.1-254-g3d300c7-dirty": false, // a source build ahead of the release
		"3.0.0+dirty":               false,
		"3.0":                       false,
		"banana":                    false,
	} {
		if got := releaseVersion(v); got != want {
			t.Errorf("releaseVersion(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestUpdateNotice(t *testing.T) {
	// Newer release → one line naming both versions and the command.
	msg := updateNotice("2.10.1", "v3.0.0")
	for _, want := range []string{"v2.10.1", "v3.0.0", "coop update", "COOP_NO_UPDATE_CHECK"} {
		if !strings.Contains(msg, want) {
			t.Errorf("notice missing %q: %q", want, msg)
		}
	}
	// Nothing to say: current, ahead, no data, or a dev build.
	for name, args := range map[string][2]string{
		"already current": {"3.0.0", "v3.0.0"},
		"ahead of latest": {"3.1.0", "v3.0.0"},
		"no cached tag":   {"3.0.0", ""},
		"dev build":       {"2.10.1-254-g3d300c7-dirty", "v3.0.0"},
	} {
		if msg := updateNotice(args[0], args[1]); msg != "" {
			t.Errorf("%s: want no notice, got %q", name, msg)
		}
	}
}

// `coop update --check` reports the binary and the box from local stamps, changing nothing —
// and needs no container runtime.
func TestCmdUpdateCheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"tag_name":"v9.0.0"}`)
	}))
	defer srv.Close()
	defer stub(&githubLatestURL, srv.URL)()
	defer stub(&Version, "2.9.0")()

	repo := t.TempDir()
	cfg := openNetwork(&config.Config{BoxHome: t.TempDir(), RepoOverride: repo, BaseImage: "coop-box"})
	// Stamp the base image as built long ago by an older definition → age + skew lines.
	box.StampImageMeta(cfg, "coop-box", "v2.0.0")
	metaPath := filepath.Join(cfg.BoxHome, "image-meta", "coop-box")
	if err := os.WriteFile(metaPath, []byte("coop v2.0.0\ndef stale\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-40 * 24 * time.Hour)
	if err := os.Chtimes(metaPath, old, old); err != nil {
		t.Fatal(err)
	}

	var lines []string
	ui.SetLiveSink(func(s string) { lines = append(lines, s) })
	defer ui.SetLiveSink(nil)

	a := &app{cfg: cfg}
	code, err := a.cmdUpdateCheck()
	if code != 0 || err != nil {
		t.Fatalf("cmdUpdateCheck: code=%d err=%v", code, err)
	}
	joined := strings.Join(lines, "\n")
	for _, want := range []string{
		"co:op v9.0.0 is available; you have v2.9.0.", // the binary line
		"was last built 40 days ago",                  // the box build age
		"It was built by co:op v2.0.0",                // the definition skew
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("--check output missing %q:\n%s", want, joined)
		}
	}

	// The check itself failing (network) is a real error for an explicit --check.
	srv.Close()
	if code, err := a.cmdUpdateCheck(); code == 0 || err == nil {
		t.Errorf("unreachable GitHub: want a non-zero exit + error, got code=%d err=%v", code, err)
	}
}

// coop update leaves the coop of the desktop app or Homebrew alone, so --check names what updates
// that coop and offers coop update for nothing but the box.
func TestCmdUpdateCheckNamesTheAppOrHomebrew(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"tag_name":"v9.0.0"}`)
	}))
	defer srv.Close()
	defer stub(&githubLatestURL, srv.URL)()
	defer stub(&Version, "2.9.0")()
	root := t.TempDir()
	for name, tc := range map[string]struct{ exe, want string }{
		"desktop app": {filepath.Join(root, "co-op.app", "Contents", "MacOS", "coop"), "Update the app to update co:op."},
		"Homebrew":    {filepath.Join(root, "Cellar", "coop", "2.9.0", "bin", "coop"), "Run brew upgrade coop to update co:op."},
	} {
		t.Run(name, func(t *testing.T) {
			defer stub(&executablePath, func() (string, error) { return tc.exe, nil })()
			cfg := openNetwork(&config.Config{BoxHome: t.TempDir(), RepoOverride: t.TempDir(), BaseImage: "coop-box"})
			box.StampImageMeta(cfg, "coop-box", "v2.0.0")
			if err := os.WriteFile(filepath.Join(cfg.BoxHome, "image-meta", "coop-box"), []byte("coop v2.0.0\ndef stale\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			var lines []string
			ui.SetLiveSink(func(s string) { lines = append(lines, s) })
			defer ui.SetLiveSink(nil)
			if code, err := (&app{cfg: cfg}).cmdUpdateCheck(); code != 0 || err != nil {
				t.Fatalf("cmdUpdateCheck: code=%d err=%v", code, err)
			}
			joined := strings.Join(lines, "\n")
			for _, want := range []string{"co:op v9.0.0 is available; you have v2.9.0.", tc.want, "Rebuild with coop build."} {
				if !strings.Contains(joined, want) {
					t.Errorf("--check output missing %q:\n%s", want, joined)
				}
			}
			if strings.Contains(joined, "Update co:op and") {
				t.Errorf("--check offered coop update for a coop it cannot update:\n%s", joined)
			}
		})
	}
}

// An image this coop never built has no stamp; the dry-run must say so instead of calling it
// current, since `coop run` is about to refuse that same image.
func TestCmdUpdateCheckNamesAnUnbuiltImage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"tag_name":"v9.0.0"}`)
	}))
	defer srv.Close()
	defer stub(&githubLatestURL, srv.URL)()
	defer stub(&Version, "9.0.0")()

	var lines []string
	ui.SetLiveSink(func(s string) { lines = append(lines, s) })
	defer ui.SetLiveSink(nil)

	a := &app{cfg: openNetwork(&config.Config{BoxHome: t.TempDir(), RepoOverride: t.TempDir(), BaseImage: "coop-box"})}
	code, err := a.cmdUpdateCheck()
	if code != 0 || err != nil {
		t.Fatalf("cmdUpdateCheck: code=%d err=%v", code, err)
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "No local build record was found for coop-box.") || !strings.Contains(joined, "coop build") {
		t.Errorf("unbuilt image must be named with the fix, got:\n%s", joined)
	}
	if strings.Contains(joined, "is current") {
		t.Errorf("an unbuilt image must not be called current:\n%s", joined)
	}
}

func TestCmdUpdateCheckVersionRelations(t *testing.T) {
	for name, tc := range map[string]struct {
		current, latest string
		want            string
		wantErr         bool
	}{
		"equal":            {"3.0.0", "v3.0.0", "co:op v3.0.0 is up to date.", false},
		"ahead":            {"3.1.0", "v3.0.0", "is newer than the latest release, v3.0.0.", false},
		"dev":              {"dev", "v3.0.0", "This is a development build: dev.", false},
		"malformed latest": {"3.0.0", "latest", "GitHub did not return a valid release version.", true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"tag_name":%q}`, tc.latest)
			}))
			defer srv.Close()
			defer stub(&githubLatestURL, srv.URL)()
			defer stub(&Version, tc.current)()
			var lines []string
			ui.SetLiveSink(func(s string) { lines = append(lines, s) })
			defer ui.SetLiveSink(nil)

			a := &app{cfg: &config.Config{BoxHome: t.TempDir(), RepoOverride: filepath.Join(t.TempDir(), "missing")}}
			code, err := a.cmdUpdateCheck()
			if (err != nil) != tc.wantErr || (code != 0) != tc.wantErr {
				t.Fatalf("code=%d err=%v, wantErr=%v", code, err, tc.wantErr)
			}
			got := strings.Join(lines, "\n")
			if err != nil {
				got += "\n" + err.Error()
			}
			if !strings.Contains(got, tc.want) {
				t.Errorf("output/error missing %q:\n%s", tc.want, got)
			}
		})
	}
}
