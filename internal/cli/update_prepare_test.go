package cli

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
)

func updateReleaseFixture(t *testing.T, binary string) string {
	t.Helper()
	t.Cleanup(stub(&Version, "2.7.2"))
	releaseAPI(t, `{"tag_name":"v2.7.3"}`, 0)
	archive := testReleaseArchive(t, binary, "coop")
	asset := fmt.Sprintf("coop_2.7.3_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	server := testReleaseServer(t, archive, releaseChecksum(asset)(archive), nil)
	t.Cleanup(server.Close)
	t.Cleanup(stub(&releaseFileURLFor, func(tag, name string) string {
		return server.URL + "/" + tag + "/" + name
	}))
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "installed coop")
	mustWrite(t, exe, "old executable")
	t.Cleanup(stub(&executablePath, func() (string, error) { return exe, nil }))
	withoutCosign(t) // the fixture release is unsigned; a cosign on this machine would refuse it
	return exe
}

func TestUpdateHandsOffToTheVerifiedInstalledExecutable(t *testing.T) {
	exe := updateReleaseFixture(t, "new executable")
	link := filepath.Join(t.TempDir(), "coop")
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stub(&executablePath, func() (string, error) { return link, nil }))
	t.Setenv("COOP_TEST_UPDATE_CUSTODY", "original environment")
	called := false
	t.Cleanup(stub(&updateExec, func(path string, args, env []string) error {
		called = true
		if path != exe || !reflect.DeepEqual(args, []string{exe, "update", "--box-only"}) || !reflect.DeepEqual(env, os.Environ()) {
			t.Fatalf("wrong installed-binary handoff: %q %q", path, args)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "new executable" {
			t.Fatalf("handoff preceded verified installation: %q / %v", data, err)
		}
		return nil
	}))
	a := &app{cfg: &config.Config{BaseImage: "old-definition-must-not-be-exported"}}
	code, err := a.cmdUpdate(nil)
	if code != 0 || err != nil || !called || a.rtSet {
		t.Fatalf("update handoff: %d / %v / called=%v / old runtime=%v", code, err, called, a.rtSet)
	}
}

func TestUpdateHandoffFailureNeverBuildsWithOldDefinitions(t *testing.T) {
	updateReleaseFixture(t, "new executable")
	t.Cleanup(stub(&updateExec, func(string, []string, []string) error { return errors.New("exec denied") }))
	a := &app{cfg: &config.Config{}}
	var code int
	var err error
	out := captureTerminal(t, func() { code, err = a.cmdUpdate(nil) })
	if code != 1 || err == nil || !strings.Contains(out, "v2.7.3 is installed") ||
		!strings.Contains(out, "Cosign is not installed, so the release signature was not verified.") ||
		!strings.Contains(out, "coop update --box-only") || a.rtSet {
		t.Fatalf("handoff failure lost installed version or continued old build: %d / %v\n%s", code, err, out)
	}
}

func TestSelfOnlyUpdateDoesNotPrepareImages(t *testing.T) {
	updateReleaseFixture(t, "new executable")
	t.Cleanup(stub(&updateExec, func(string, []string, []string) error {
		t.Fatal("self-only attempted image handoff")
		return nil
	}))
	a := &app{cfg: &config.Config{}}
	if code, err := a.cmdUpdate([]string{"--self-only"}); code != 0 || err != nil || a.rtSet {
		t.Fatalf("self-only: %d / %v", code, err)
	}
}

func TestUpdateBoxUsesTheEffectiveNetworkMode(t *testing.T) {
	for _, mode := range []string{"open", "none", "filtered"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			cfg := projectBoxConfig(t, true)
			cfg.SetEgress(mode)
			a := &app{cfg: cfg, rt: buildShim{daemonUp: true}.build(t), rtSet: true}
			var code int
			var err error
			out := captureTerminal(t, func() { code, err = a.cmdUpdate([]string{"--box-only"}) })
			if mode == "filtered" {
				// This fixture has no Docker API. It must reach the filtered builder rather than
				// execute ordinary project instructions and falsely report a ready image.
				if code != 1 || err == nil || !strings.Contains(out, "Updating the filtered box image") ||
					strings.Contains(out, "[Build output]") || strings.Contains(out, "Box image updated") {
					t.Fatalf("filtered update used ordinary build: %d / %v\n%s", code, err, out)
				}
			} else if code != 0 || err != nil || !strings.Contains(out, "[Build output]") || !strings.Contains(out, "Box image updated") {
				t.Fatalf("%s update did not retain ordinary explicit build: %d / %v\n%s", mode, code, err, out)
			}
		})
	}
}

// A full update that finds no release source still updates the box, and says how to get a build
// that finds its releases instead of suggesting the same lookup later.
func TestUpdateNamesAMissingReleaseSourceAndContinues(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Cleanup(stub(&Version, "2.7.2"))
	releaseAPI(t, "", http.StatusNotFound)
	exe := filepath.Join(t.TempDir(), "coop")
	mustWrite(t, exe, "installed coop")
	t.Cleanup(stub(&executablePath, func() (string, error) { return exe, nil }))
	cfg := &config.Config{RepoOverride: t.TempDir(), BoxHome: t.TempDir(), BaseImage: "coop-box"}
	cfg.SetEgress("open")
	a := &app{cfg: cfg, rt: buildShim{daemonUp: true}.build(t), rtSet: true}
	var code int
	out := captureTerminal(t, func() { code, _ = a.cmdUpdate(nil) })
	if code != 0 || !strings.Contains(out, "Reinstall co:op with: "+reinstallCommand+"\n  Continuing with the box update.") ||
		strings.Contains(out, "again later") || !strings.Contains(out, "Box image updated") {
		t.Fatalf("update with a missing release source = %d:\n%s", code, out)
	}
}

func TestUpdateCheckDoesNotReportOrdinaryImageForFilteredProject(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Cleanup(stub(&Version, "2.7.2"))
	releaseAPI(t, `{"tag_name":"v2.7.2"}`, 0)
	cfg := projectBoxConfig(t, true)
	cfg.SetEgress("filtered")
	a := &app{cfg: cfg}
	var code int
	var err error
	out := captureTerminal(t, func() { code, err = a.cmdUpdateCheck() })
	if code != 0 || err != nil || a.rtSet || strings.Contains(out, "No local build record") ||
		!strings.Contains(out, "--check does not inspect Docker") {
		t.Fatalf("filtered dry run reported an unrelated ordinary image: %d / %v\n%s", code, err, out)
	}
}

// The test process is the old updater; exec replaces it with the newly installed fixture.
// Nothing touches the user's binary or container runtime.
func TestUpdateActuallyExecutesTheInstalledRelease(t *testing.T) {
	if os.Getenv("COOP_TEST_UPDATE_EXEC_CHILD") == "1" {
		Version = "2.7.2"
		githubLatestURL = os.Getenv("COOP_TEST_UPDATE_API")
		releaseRoot := os.Getenv("COOP_TEST_UPDATE_RELEASE")
		releaseFileURLFor = func(tag, name string) string { return releaseRoot + "/" + tag + "/" + name }
		executablePath = func() (string, error) { return os.Getenv("COOP_TEST_UPDATE_EXECUTABLE"), nil }
		a := &app{cfg: &config.Config{BaseImage: "old definition"}}
		code, err := a.cmdUpdate(nil)
		t.Fatalf("installed executable did not replace old process: %d / %v", code, err)
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"tag_name":"v2.7.3"}`)
	}))
	defer api.Close()
	marker := filepath.Join(t.TempDir(), "continued")
	body := "#!/bin/sh\n[ \"$1\" = update ] && [ \"$2\" = --box-only ] && [ \"$#\" = 2 ] || exit 92\n" +
		"[ \"$COOP_TEST_UPDATE_CUSTODY\" = original ] || exit 93\n" +
		"printf '%s\\n%s\\n' \"$0\" \"$PWD\" > \"$COOP_TEST_UPDATE_MARKER\"\nexit 37\n"
	archive := testReleaseArchive(t, body, "coop")
	asset := fmt.Sprintf("coop_2.7.3_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	release := testReleaseServer(t, archive, releaseChecksum(asset)(archive), nil)
	defer release.Close()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "coop")
	mustWrite(t, exe, "old")
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, "-test.run=^TestUpdateActuallyExecutesTheInstalledRelease$")
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "COOP_TEST_UPDATE_EXEC_CHILD=1", "COOP_TEST_UPDATE_API="+api.URL,
		"COOP_TEST_UPDATE_RELEASE="+release.URL, "COOP_TEST_UPDATE_EXECUTABLE="+exe,
		"COOP_TEST_UPDATE_CUSTODY=original", "COOP_TEST_UPDATE_MARKER="+marker,
		"PATH="+pathWithoutCosign()) // the fixture release is unsigned
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 37 {
		t.Fatalf("new executable's exit was not propagated: %v\n%s", err, output)
	}
	data, err := os.ReadFile(marker)
	if err != nil || string(data) != exe+"\n"+cwd+"\n" {
		t.Fatalf("installed executable/cwd changed: %q / %v", data, err)
	}
}

// A new terminal opens in the home folder, and the installer's update step runs from there: first
// the update, then the --box-only run it hands off to. Both prepare the shared image and read
// nothing of the folder, a planted Dockerfile included.
func TestUpdateFromTheHomeFolderPreparesTheSharedImage(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Chdir(home)
	writeTaskFile(t, filepath.Join(home, ".agent", "Dockerfile"), "FROM scratch\n")
	newApp := func() *app {
		return &app{cfg: &config.Config{BoxHome: t.TempDir(), ConfigDir: t.TempDir(), BaseImage: "coop-box"}, rt: buildShim{daemonUp: true}.build(t), rtSet: true}
	}
	check := func(what, out string, code int, err error) {
		t.Helper()
		if code != 0 || err != nil || !strings.Contains(out, "Updating the co:op box") || !strings.Contains(out, "Box image updated") || strings.Contains(out, "Dockerfile") {
			t.Fatalf("%s from the home folder did not prepare the shared image: %d / %v\n%s", what, code, err, out)
		}
	}

	var code int
	var err error
	out := captureTerminal(t, func() { code, err = newApp().dispatch([]string{"update", "--box-only"}) })
	check("update --box-only", out, code, err)

	// The full update installs a release, then runs the installed binary's --box-only from the same folder.
	updateReleaseFixture(t, "new executable")
	t.Cleanup(stub(&updateExec, func(_ string, args []string, _ []string) error {
		c, e := newApp().dispatch(args[1:])
		if c != 0 || e != nil {
			return fmt.Errorf("handoff exited %d: %v", c, e)
		}
		return nil
	}))
	out = captureTerminal(t, func() { code, err = newApp().dispatch([]string{"update"}) })
	check("update", out, code, err)
	if strings.Contains(out, "was not prepared") {
		t.Fatalf("update reported an unprepared image:\n%s", out)
	}
}

// With no runtime to build with, nothing was built: the update names what is missing, not a build.
func TestUpdateWithoutARuntimeNamesTheRuntime(t *testing.T) {
	for _, tc := range []struct{ setting, want string }{
		{"", "No container runtime found — install Docker or Apple 'container' (macOS 26)."},
		{"docker", `Runtime "docker" not found (from COOP_RUNTIME) — install it, or unset COOP_RUNTIME to auto-detect.`},
	} {
		cfg := freshConfig(t)
		cfg.RepoOverride, cfg.RuntimeName = t.TempDir(), tc.setting
		t.Setenv("PATH", t.TempDir())
		var code int
		out := captureStderr(t, func() {
			var err error
			code, err = (&app{cfg: cfg}).cmdUpdate([]string{"--box-only"})
			code = reportExit(code, err)
		})
		if code != 1 || !strings.Contains(out, "Could not update the box image") || !strings.Contains(out, tc.want) ||
			!strings.Contains(out, "Then run coop update --box-only.") || strings.Contains(out, "build error") {
			t.Errorf("COOP_RUNTIME=%q: exit %d\n%s\nwant %q and no build error", tc.setting, code, out, tc.want)
		}
	}
}
