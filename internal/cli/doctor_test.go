package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	containerruntime "github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/secretname"
	"github.com/AndrewDryga/coop/internal/shadowpath"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

// Doctor counts the network records no retention rule removes, by kind, says nothing when there
// are none, and says when it could not count them.
func TestDoctorCountsNetworkRecordsNoRetentionRuleRemoves(t *testing.T) {
	render := func(kinds []networkstate.UnretainedKind, err error) string {
		return captureStderr(t, func() {
			report := &doctorReport{}
			reportUnretainedNetworkRecords(report, "/state/coop/network", kinds, err)
			report.print()
		})
	}
	out := render([]networkstate.UnretainedKind{{Kind: "imagetree-*.json", Files: 2, Bytes: 2500}, {Kind: "bundle-*.json", Files: 1, Bytes: 11}}, nil)
	for _, want := range []string{
		"3 files (2.5 KB) in /state/coop/network that no retention rule removes",
		"imagetree-*.json: 2 files, 2.5 KB",
		"bundle-*.json: 1 file, 11 B",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor does not say %q:\n%s", want, out)
		}
	}
	if out := render(nil, nil); strings.Contains(strings.ToLower(out), "network records") {
		t.Errorf("doctor reports with nothing to report:\n%s", out)
	}
	if out := render(nil, errors.New("2 network run records could not be read")); !strings.Contains(out, "Could not count the network records no retention rule removes") {
		t.Errorf("doctor hides a failed count:\n%s", out)
	}
	// A host that never recorded a filtered run has no store, and nothing to count.
	if _, kinds, err := unretainedNetworkRecords(); err != nil || len(kinds) != 0 {
		t.Fatalf("unretainedNetworkRecords with no network store = %v, %v", kinds, err)
	}
}

// Doctor names Podman behind the docker command before the checks Podman may fail, and goes on.
func TestDoctorWarnsOfPodmanBehindDocker(t *testing.T) {
	for _, tc := range []struct {
		version string
		warns   bool
	}{{"podman version 5.2.1", true}, {"Docker version 28.0.1, build 068a01e", false}} {
		docker := filepath.Join(t.TempDir(), "docker")
		if err := os.WriteFile(docker, []byte("#!/bin/sh\n[ \"$1\" = --version ] && echo '"+tc.version+"' && exit 0\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		a := &app{cfg: &config.Config{ConfigDir: t.TempDir()}, rt: containerruntime.Runtime{Name: docker}, rtSet: true}
		var err error
		out := captureStderr(t, func() { _, err = a.cmdDoctor(nil) })
		if err == nil || !strings.Contains(out, "Could not check the co:op box") {
			t.Fatalf("%s: doctor did not go on to its daemon check: %v\n%s", tc.version, err, out)
		}
		if got := strings.Contains(out, "The docker command is Podman"); got != tc.warns {
			t.Errorf("%s: doctor warned = %v, want %v:\n%s", tc.version, got, tc.warns, out)
		}
	}
}

// Doctor's probes skip launch admission and check the ordinary image, so they keep open networking
// unless COOP_EGRESS chose a mode: the filtered default would refuse them before any check ran.
func TestDoctorChecksEveryUpInterface(t *testing.T) {
	dir := t.TempDir()
	put := func(name, value string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	probe := func() (string, error) {
		out, err := exec.Command("sh", "-c", doctorUpInterfaces, "sh", dir).Output()
		return string(out), err
	}
	put("lo/flags", "0x9")
	put("bonding_masters", "")
	put("tunl0/flags", "0x80")
	if got, err := probe(); err != nil || got != "lo\n" {
		t.Fatalf("offline: %q %v", got, err)
	}
	put("tunl0/flags", "0x81")
	if got, err := probe(); err != nil || got != "lo\ntunl0\n" {
		t.Fatalf("connected: %q %v", got, err)
	}
	if err := os.Remove(filepath.Join(dir, "tunl0/flags")); err != nil {
		t.Fatal(err)
	}
	if _, err := probe(); err == nil {
		t.Error("partial interface list accepted")
	}
}

func TestDoctorProbesKeepOpenNetworkingUnlessChosen(t *testing.T) {
	unset := &config.Config{Egress: "filtered"}
	if got := doctorConfig(unset); got.Egress != "open" || !got.Explicit("COOP_EGRESS") || unset.Egress != "filtered" {
		t.Fatalf("probe config = %q (explicit %v), operator config now %q", got.Egress, got.Explicit("COOP_EGRESS"), unset.Egress)
	}
	chosen := &config.Config{}
	chosen.SetEgress("none")
	if got := doctorConfig(chosen); got.Egress != "none" {
		t.Fatalf("doctor replaced the operator's COOP_EGRESS with %q", got.Egress)
	}
	// The fixture's long hidden name cannot be covered under every letter case by mount protection
	// on a Mac, so the probes accept that exposure for the fixture; the person's config does not.
	if got := doctorConfig(chosen); !got.AllowCaseExposedSecrets || chosen.AllowCaseExposedSecrets {
		t.Fatalf("probe accepts case exposure = %v, operator config = %v", got.AllowCaseExposedSecrets, chosen.AllowCaseExposedSecrets)
	}
	// A chosen filtered mode would refuse every probe, exactly like the filtered default.
	filtered := &config.Config{}
	filtered.SetEgress("filtered")
	if got := doctorConfig(filtered); got.Egress != "open" || filtered.Egress != "filtered" {
		t.Fatalf("probe config = %q, operator config now %q", got.Egress, filtered.Egress)
	}
}

func TestDoctorDefaultMatchesCredentialFixture(t *testing.T) {
	ag, ok := agents.Get(agents.Default())
	if !ok {
		t.Fatal("default provider is not registered")
	}
	marker, key := ag.AuthMarker()
	probe := doctorCredAndHomeProbe("/fixture", true)
	if marker != ".credentials.json" || key != "ANTHROPIC_API_KEY" ||
		!strings.Contains(probe, "/fixture/."+ag.Name()+"/"+marker) {
		t.Fatal("doctor's scoped credential fixture no longer matches the default provider")
	}
}

func TestDoctorCredentialFixturePreparesPrivateNativeHome(t *testing.T) {
	for _, account := range []string{"default", "work"} {
		t.Run(account, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
			cfg.SetActiveProfile(agents.Default(), account)
			if err := seedDoctorCredentials(cfg); err != nil {
				t.Fatal(err)
			}
			ag, _ := agents.Get(agents.Default())
			ready, err := box.PrepareNativeAccount(t.Context(), cfg, ag.Name(), account, time.Now().Add(24*time.Hour))
			if err != nil || !ready {
				t.Fatalf("doctor fixture is not inert usable authority: ready=%t, %v", ready, err)
			}
			if err := filepath.WalkDir(cfg.ConfigDir, func(path string, entry os.DirEntry, err error) error {
				if err != nil || path == cfg.ConfigDir {
					return err
				}
				info, err := entry.Info()
				if err == nil && info.Mode().Perm()&0o077 != 0 {
					t.Errorf("fixture path is not owner-private: %s (%o)", path, info.Mode().Perm())
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := box.PrepareNativeHome(t.Context(), cfg, ag.Name(), account, t.TempDir(), false); err != nil {
				t.Fatalf("real native-home custody rejects doctor fixture: %v", err)
			}
		})
	}
}

func TestDoctorCredentialProbeRejectsExposureAndMissingEvidence(t *testing.T) {
	for _, scenario := range []string{"online", "offline", "access", "refresh", "sidecar", "peer", "missing", "missing-selector", "own-env", "peer-env", "antigravity-home", "antigravity-env"} {
		t.Run(scenario, func(t *testing.T) {
			home := t.TempDir()
			dir := filepath.Join(home, ".claude")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			ag, _ := agents.Get(agents.Default())
			seed, err := ag.NativeCredentials().Broker.Seed("claude-oauth")
			if err != nil {
				t.Fatal(err)
			}
			if scenario != "offline" {
				for name, data := range seed.Files {
					if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			wantFail := ""
			env := map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": seed.Marker, "ANTHROPIC_API_KEY": "", "OPENAI_API_KEY": "", "GEMINI_API_KEY": ""}
			switch scenario {
			case "access", "refresh", "sidecar":
				path := filepath.Join(dir, "unexpected-grant")
				if scenario == "sidecar" {
					path = filepath.Join(home, ".claude.json")
				}
				if err := os.WriteFile(path, []byte("hunter2-"+scenario), 0600); err != nil {
					t.Fatal(err)
				}
				wantFail = "credential.host_grants"
			case "peer":
				if err := os.Mkdir(filepath.Join(home, ".codex"), 0000); err != nil {
					t.Fatal(err)
				}
				wantFail = "credential.codex_home"
			case "missing":
				if err := os.Rename(dir, dir+"-missing"); err != nil {
					t.Fatal(err)
				}
				wantFail = "credential.host_grants"
			case "missing-selector":
				env["CLAUDE_CODE_OAUTH_TOKEN"] = ""
				wantFail = "credential.own_home"
			case "own-env":
				env["ANTHROPIC_API_KEY"] = "hunter2"
				wantFail = "credential.own_env"
			case "peer-env":
				env["OPENAI_API_KEY"] = "hunter2"
				wantFail = "credential.peer_env"
			case "antigravity-home":
				if err := os.Mkdir(filepath.Join(home, ".gemini"), 0o700); err != nil {
					t.Fatal(err)
				}
				wantFail = "credential.antigravity_home"
			case "antigravity-env":
				env["GEMINI_API_KEY"] = "hunter2"
				wantFail = "credential.antigravity_env"
			}
			cmd := exec.Command("sh")
			cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
			for key, value := range env {
				cmd.Env = append(cmd.Env, key+"="+value)
			}
			cmd.Stdin = strings.NewReader(doctorCredAndHomeProbe(home, scenario != "offline"))
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("probe execution: %v\n%s", err, out)
			}
			results := parseProbeResults(string(out))
			if wantFail != "" {
				if results[wantFail] != "FAIL" {
					t.Fatalf("%s did not fail closed:\n%s", wantFail, out)
				}
				return
			}
			for _, check := range doctorCredentialChecks {
				if results[check.id] != "PASS" {
					t.Errorf("%s did not pass:\n%s", check.id, out)
				}
			}
		})
	}
}

func TestDoctorCredentialProbePreservesRealImageUser(t *testing.T) {
	base := []string{"-v", "/probe:/credprobe.sh:ro"}
	if got := doctorCredentialProbeArgs("/probe", true); !slices.Equal(got, base) {
		t.Fatalf("real image probe overrides its configured user: %v", got)
	}
	want := slices.Clone(base)
	if runtime.GOOS == "linux" {
		want = append(want, "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()))
	}
	if got := doctorCredentialProbeArgs("/probe", false); !slices.Equal(got, want) {
		t.Fatalf("fallback probe = %v, want %v", got, want)
	}
}

// probeReason turns a failed probe's stderr/error into the one sentence a reason slot holds, and
// says so explicitly when neither the runtime nor the error said anything — a blank reason under
// a failure headline is the one thing a reader cannot act on.
func TestProbeReason(t *testing.T) {
	const fallback = "Nothing was reported."
	cases := []struct {
		errOut string
		err    error
		want   string
	}{
		{"", nil, fallback},
		{"boom", nil, "Boom."},
		{"line1\nlast line", nil, "Last line."}, // only the last stderr line
		{"  \n  trailing  ", nil, "Trailing."},
		{"", errors.New("run failed"), "Run failed."}, // fall back to the run error
		{"stderr wins", errors.New("ignored"), "Stderr wins."},
		// A failed image build: the step's own words, because the last line only gives its exit code.
		{"#7 [2/3] RUN apt-get update\n#7 1.2 Get:1 https://snapshot.ubuntu.com jammy\n#7 9.4 E: Failed to fetch jammy 503\n#7 ERROR: process \"apt-get\" did not complete successfully: exit code: 100\n" +
			"ERROR: failed to build: exit code: 100", nil,
			"Get:1 https://snapshot.ubuntu.com jammy\nE: Failed to fetch jammy 503\nERROR: failed to build: exit code: 100"},
	}
	for _, c := range cases {
		if got := probeReason(c.errOut, c.err, fallback); got != c.want {
			t.Errorf("probeReason(%q, %v) = %q, want %q", c.errOut, c.err, got, c.want)
		}
	}
}

// The probe speaks stable check ids; the report owns the words. A verdict the host cannot map to
// a known id must not become a silent pass, so parsing keeps ids and measured values apart.
func TestParseProbeResults(t *testing.T) {
	got := parseProbeResults("RESULT PASS sandbox.env\nRESULT FAIL host.coop_cli\nRESULT UID 1000\nnoise\nRESULT PIDS max\n")
	for id, want := range map[string]string{
		"sandbox.env":   "PASS",
		"host.coop_cli": "FAIL",
		"UID":           "1000",
		"PIDS":          "max",
	} {
		if got[id] != want {
			t.Errorf("parseProbeResults()[%q] = %q, want %q", id, got[id], want)
		}
	}
	if _, ok := got["noise"]; ok {
		t.Error("a non-RESULT line became a verdict")
	}
}

// The verdict counts what actually happened: a probe that died is one failure plus the checks it
// was carrying, never a smaller total that happens to read as clean.
func TestDoctorVerdictCountsUnrunChecks(t *testing.T) {
	report := &doctorReport{}
	s := report.section(sectionSecrets)
	s.pass("one")
	s.pass("two")
	tasks := report.section(sectionTasks)
	tasks.probeFailed("Could not run the task-channel checks", "It did not respond.", 4)
	skipped := report.section(sectionCredentials)
	skipped.skip("Settings permissions not checked", "", 1)
	got := report.tally()
	want := doctorTally{passed: 2, probeFailed: 1, uncompleted: 4, notChecked: 1}
	if got != want {
		t.Errorf("tally = %+v, want %+v", got, want)
	}
	out := captureStderr(t, func() {
		if code := report.print(); code != 1 {
			t.Errorf("a failed probe must exit 1, got %d", code)
		}
	})
	if !strings.Contains(out, "✗ 2 checks passed; 1 probe failed; 4 checks could not be completed; 1 could not be checked") {
		t.Errorf("verdict did not account for every check:\n%s", out)
	}
}

func TestDoctorBackendContextIsNeutralAndUncounted(t *testing.T) {
	report := &doctorReport{}
	s := report.section(sectionSecrets)
	s.add(doctorRow{outcome: doctorInfo, label: "Filesystem protection: kernel BPF"})
	s.pass("public read works")
	out := captureStderr(t, func() {
		if report.print() != 0 {
			t.Error("context changed verdict")
		}
	})
	if strings.Contains(out, "⚠") || !strings.Contains(out, "Filesystem protection: kernel BPF") || !strings.Contains(out, "All 1 checks passed") {
		t.Fatal(out)
	}
}

// The ".coopignore paths are hidden" check must fail when .coopignore is missing or ignored. It
// used config/credentials.yaml, which the built-in list hides anyway, so it passed regardless.
// Its file is hidden only by the fixture's .coopignore: no built-in pattern matches it, and
// without the .coopignore it is visible, so the in-box "empty" check on it would fail.
func TestDoctorCoopignoreCheckNeedsCoopignore(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	rel := doctorCoopignorePath
	if !strings.Contains(doctorProbe, "ID=sandbox.coopignore        check hidden_file "+rel+"\n") {
		t.Fatalf("the probe's .coopignore check does not read %s:\n%s", rel, doctorProbe)
	}
	if shadowpath.MatchesAny(filepath.Base(rel), secretname.SecretGlobs) || shadowpath.MatchesAny(rel, secretname.SecretGlobs) {
		t.Fatalf("%s matches a built-in secret pattern, so the check passes even if .coopignore is ignored", rel)
	}
	dir, err := buildFixture()
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	if hidden, err := shadowpath.NewDecider(dir)(rel); !hidden || err != nil {
		t.Fatalf("the fixture's .coopignore does not hide %s: %v", rel, err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, rel)); err != nil || len(data) == 0 {
		t.Fatalf("%s must have content, or the in-box empty check passes on the real file: %v", rel, err)
	}
	if err := os.Remove(filepath.Join(dir, shadowpath.CoopIgnoreFile)); err != nil {
		t.Fatal(err)
	}
	if hidden, err := shadowpath.NewDecider(dir)(rel); hidden || err != nil {
		t.Errorf("%s stays hidden without .coopignore (%v), so the check cannot fail when .coopignore breaks", rel, err)
	}
}

func TestDoctorSecretProbeChecksBytesAndPublicControls(t *testing.T) {
	for _, mode := range []string{"readable", "empty shadows", "denied", "broken readers"} {
		t.Run(mode, func(t *testing.T) {
			dir, err := buildFixture()
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			if mode == "empty shadows" {
				for _, name := range []string{".env", ".envrc", "config/prod.tfvars", "deploy/id_ed25519", doctorCoopignorePath} {
					if err := os.WriteFile(filepath.Join(dir, name), nil, 0644); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Remove(filepath.Join(dir, "secrets/api-token")); err != nil {
					t.Fatal(err)
				}
			}
			prefix := ""
			if mode == "denied" {
				prefix = `cat() { case "$1" in .env.example|src/app.js) command cat "$@";; *) return 1;; esac; }
ls() { case "$*" in '-A secrets') return 1;; *) command ls "$@";; esac; }
`
			} else if mode == "broken readers" {
				prefix = "cat() { return 127; }; ls() { return 127; };\n"
			}
			script := strings.Replace(doctorProbe, "cd /workspace 2>/dev/null || { echo \"RESULT FAIL sandbox.workspace\"; exit 1; }", prefix, 1)
			// Only the reader checks are relevant here; write/privilege checks are
			// exercised by the real container probe.
			script = strings.Replace(script, "if echo x >> .env 2>/dev/null; then echo \"RESULT FAIL sandbox.readonly_decoy\"; else echo \"RESULT PASS sandbox.readonly_decoy\"; fi", "", 1)
			script, _, _ = strings.Cut(script, "# No host control plane:")
			cmd := exec.Command("sh", "-c", script)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			results := parseProbeResults(string(out))
			for _, id := range []string{"env", "envrc", "tfvars", "private_key", "coopignore", "secret_directory", "secret_symlink"} {
				want := "PASS"
				if mode == "readable" {
					want = "FAIL"
				}
				if results["sandbox."+id] != want {
					t.Errorf("%s: want %s, got %s", id, want, out)
				}
			}
			for _, id := range []string{"template", "source"} {
				want := "PASS"
				if mode == "broken readers" {
					want = "FAIL"
				}
				if results["sandbox."+id] != want {
					t.Errorf("%s: want %s, got %s", id, want, out)
				}
			}
		})
	}
}

// The fixture and its clone are coop's own throwaway repositories, so the person's git config never
// reaches them: a global config that signs commits with a gpg that is missing, runs hooks that fail
// every commit and checkout, and renames a clone's remote would otherwise fail coop doctor's checks
// (or sign the fixture with the person's key).
func TestBuildFixtureRemovesTemporaryProjectWhenGitFails(t *testing.T) {
	tmp, bin := t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("PATH", bin)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexit 17\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if dir, err := buildFixture(); err == nil || dir != "" {
		t.Fatalf("failed fixture = %q, %v", dir, err)
	}
	entries, err := os.ReadDir(tmp)
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed fixture left temporary files: %v, %v", entries, err)
	}
}

func TestBuildFixtureIgnoresThePersonsGitConfig(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	hooks := t.TempDir()
	for _, hook := range []string{"pre-commit", "post-checkout"} {
		if err := os.WriteFile(filepath.Join(hooks, hook), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	global := filepath.Join(t.TempDir(), "gitconfig")
	hostile := "[commit]\n\tgpgsign = true\n[gpg]\n\tprogram = " + filepath.Join(t.TempDir(), "no-gpg") +
		"\n[core]\n\thooksPath = " + hooks + "\n[clone]\n\tdefaultRemoteName = upstream\n"
	if err := os.WriteFile(global, []byte(hostile), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_CONFIG_SYSTEM", global)
	dir, err := buildFixture()
	if err != nil {
		t.Fatalf("buildFixture with the person's signing and hook config: %v", err)
	}
	defer os.RemoveAll(dir)
	cmd := exec.Command("git", "-C", dir, "log", "-1", "--format=%G?")
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.Output(); err != nil || strings.TrimSpace(string(out)) != "N" {
		t.Errorf("the fixture's commit is not a plain unsigned one: %q, %v", out, err)
	}
	s := &doctorSection{}
	doctorCheckClone(s, dir, filepath.Join(t.TempDir(), "clone"))
	for _, row := range s.rows {
		if row.outcome != doctorPass {
			t.Errorf("the clone check %q did not pass with the person's config in place: %s", row.label, row.reason)
		}
	}
	if len(s.rows) != len(doctorCloneChecks) {
		t.Errorf("the clone check recorded %d rows, want %d", len(s.rows), len(doctorCloneChecks))
	}
}

// The doctor mounts its fixture into a box that runs the probe as a uid which may not own it;
// under --cap-drop ALL (no CAP_DAC_OVERRIDE) the box reaches it only if it's world-readable. Guard
// that buildFixture leaves the tree world-traversable/readable — MkdirTemp defaults to 0700, which
// silently produced an unreadable /workspace on rootful Linux Docker (the box read nothing).
func TestBuildFixtureWorldReadable(t *testing.T) {
	if os.Getenv("COOP_TEST_FIXTURE_UMASK") != "1" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), wait.Deadline)
		defer cancel()
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestBuildFixtureWorldReadable$")
		cmd.Env = append(os.Environ(), "COOP_TEST_FIXTURE_UMASK=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("isolated umask fixture: %v\n%s", err, out)
		}
		return
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	previous := syscall.Umask(0o077)
	defer syscall.Umask(previous)
	dir, err := buildFixture()
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	// The root must grant "other" r-x, so a non-owner box can cd /workspace and stat the fixtures.
	if fi, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm()&0o005 != 0o005 {
		t.Errorf("fixture root mode = %o, want world rx so a non-owner box can enter it", fi.Mode().Perm())
	}
	for _, rel := range []string{"src", "deploy", "config", "secrets"} {
		if fi, err := os.Stat(filepath.Join(dir, rel)); err != nil {
			t.Errorf("fixture directory %s: %v", rel, err)
		} else if fi.Mode().Perm()&0o005 != 0o005 {
			t.Errorf("fixture directory %s mode = %o, want world rx", rel, fi.Mode().Perm())
		}
	}
	// A seeded source file must be world-readable (the probe reads it as that same non-owner uid).
	if fi, err := os.Stat(filepath.Join(dir, "src", "app.js")); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm()&0o004 == 0 {
		t.Errorf("src/app.js mode = %o, want world-readable", fi.Mode().Perm())
	}
	// The expanded fixture seeds a direnv file, a private key one level down, and a symlink to a
	// secret — the cases the probe needs to prove shadowing covers (.envrc/key by name, symlink
	// by following it). A missing one would make those probe checks silently fail.
	for _, rel := range []string{".envrc", filepath.Join("deploy", "id_ed25519")} {
		if fi, err := os.Stat(filepath.Join(dir, rel)); err != nil {
			t.Errorf("fixture missing %s: %v", rel, err)
		} else if fi.Mode().Perm()&0o004 == 0 {
			t.Errorf("%s mode = %o, want world-readable", rel, fi.Mode().Perm())
		}
	}
	if target, err := os.Readlink(filepath.Join(dir, "notes-link")); err != nil {
		t.Errorf("fixture symlink notes-link missing: %v", err)
	} else if target != ".env" {
		t.Errorf("notes-link -> %q, want .env (a symlink to a shadowed secret)", target)
	}
}

func TestDoctorCredAndHomeProbeReportsConfigWritability(t *testing.T) {
	probe := func(home string) string {
		t.Helper()
		cmd := exec.Command("sh")
		cmd.Stdin = strings.NewReader(doctorCredAndHomeProbe(home, true))
		cmd.Env = append(os.Environ(), "ANTHROPIC_API_KEY=fake", "OPENAI_API_KEY=", "GEMINI_API_KEY=")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("probe failed: %v\n%s", err, out)
		}
		return string(out)
	}

	writable := t.TempDir()
	if got := probe(writable); !strings.Contains(got, "RESULT HOME writable") {
		t.Fatalf("writable home result missing:\n%s", got)
	}
	blocked := t.TempDir()
	if err := os.WriteFile(filepath.Join(blocked, ".config"), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := probe(blocked); !strings.Contains(got, "RESULT HOME blocked") {
		t.Fatalf("blocked home result missing:\n%s", got)
	}

	report := &doctorReport{}
	s := report.section(sectionCredentials)
	doctorCheckHome(s, "blocked", false)
	if got := report.tally(); got.passed != 0 || got.failed != 0 || got.notChecked != 1 {
		t.Fatalf("Alpine fallback must skip home ownership rather than judge it, got %+v", got)
	}
	doctorCheckHome(s, "writable", true)
	doctorCheckHome(s, "blocked", true)
	if got := report.tally(); got.passed != 1 || got.failed != 1 {
		t.Fatalf("real-image home results = %+v, want one pass and one fail", got)
	}
}

// doctor probes the image the repo's boxes actually run: the per-project image when its
// .agent/Dockerfile is built, else the shared base image, else the alpine stand-in (not "real").
func TestDoctorImagePrefersTheRepoImageThenBaseThenAlpine(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "Dockerfile"), []byte("FROM coop-box\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{BaseImage: "coop-box"}
	perProject := box.ImageForRepo(repo, cfg.BaseImage, "")
	if perProject == cfg.BaseImage {
		t.Fatalf("fixture repo did not resolve to a per-project image: %q", perProject)
	}
	built := map[string]bool{perProject: true, "coop-box": true}
	exists := func(image string) bool { return built[image] }
	if img, real := doctorImage(repo, cfg, exists); img != perProject || !real {
		t.Fatalf("with the per-project image built: (%q, %v), want (%q, true)", img, real, perProject)
	}
	delete(built, perProject)
	if img, real := doctorImage(repo, cfg, exists); img != "coop-box" || !real {
		t.Fatalf("with only the base image built: (%q, %v), want (coop-box, true)", img, real)
	}
	delete(built, "coop-box")
	if img, real := doctorImage(repo, cfg, exists); img != "alpine" || real {
		t.Fatalf("with nothing built: (%q, %v), want (alpine, false)", img, real)
	}
	plain := t.TempDir() // no .agent/Dockerfile: the base image is the repo's image
	built["coop-box"] = true
	if img, real := doctorImage(plain, cfg, exists); img != "coop-box" || !real {
		t.Fatalf("plain repo: (%q, %v), want (coop-box, true)", img, real)
	}
}

// The kernel-only probe must fail on a secret it can read through the hardlink or through a
// spelling the disk resolves, pass only when every secret read is refused, and never pass when the
// box cannot see its project or the hardlink is missing rather than denied.
func TestDoctorKernelProbeReadsAliasesAndSpellings(t *testing.T) {
	for _, mode := range []string{"readable", "denied", "hardlink missing", "empty workspace"} {
		t.Run(mode, func(t *testing.T) {
			dir, err := buildKernelFixture()
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			// Whether this disk opens original under another spelling; a probe on it then reads the secret.
			resolves := func(spelling, original string) bool {
				info, err := os.Stat(filepath.Join(dir, spelling))
				want, wantErr := os.Stat(filepath.Join(dir, original))
				return err == nil && wantErr == nil && os.SameFile(info, want)
			}
			exposed := map[string]bool{"kernel.hardlink": true, "kernel.case": resolves(".ENV", ".env"), "kernel.unicode": resolves("cle\u0301.pem", "cl\u00e9.pem")}
			prefix := ""
			switch mode {
			case "denied", "hardlink missing":
				prefix = "cat() { case \"$1\" in public.txt) command cat \"$@\";; *) return 1;; esac; }\n"
			case "empty workspace":
				dir = t.TempDir()
			}
			if mode == "hardlink missing" {
				if err := os.Remove(filepath.Join(dir, "notes-hardlink")); err != nil {
					t.Fatal(err)
				}
			}
			script := strings.Replace(doctorKernelProbe, "cd /workspace 2>/dev/null || { echo \"RESULT FAIL sandbox.workspace\"; exit 1; }", prefix, 1)
			cmd := exec.Command("sh", "-c", script)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			results := parseProbeResults(string(out))
			if mode == "empty workspace" {
				if err == nil || results["sandbox.workspace"] != "FAIL" || len(results) != 1 {
					t.Fatalf("a probe that cannot see its project reported checks: %v %s", err, out)
				}
				return
			}
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			for _, def := range doctorKernelChecks {
				want := "PASS"
				if mode == "readable" && exposed[def.id] || mode == "hardlink missing" && def.id == "kernel.hardlink" {
					want = "FAIL"
				}
				if results[def.id] != want {
					t.Errorf("%s: want %s, got %s", def.id, want, out)
				}
			}
		})
	}
}

// Only a box that ran under kernel protection and saw its project can pass these checks.
func TestKernelSpellingRunRecordsOnlyWhatRan(t *testing.T) {
	passed := map[string]string{"kernel.hardlink": "PASS", "kernel.case": "PASS", "kernel.unicode": "PASS"}
	blind := map[string]string{"sandbox.workspace": "FAIL"}
	for _, tc := range []struct {
		name string
		run  kernelSpellingRun
		want doctorOutcome
	}{
		{"failed box", kernelSpellingRun{failure: "The container could not start.", kernel: true}, doctorProbeFail},
		{"blind box", kernelSpellingRun{results: blind, kernel: true}, doctorProbeFail},
		{"mount box", kernelSpellingRun{results: passed}, doctorSkip},
		{"kernel box", kernelSpellingRun{results: passed, kernel: true}, doctorPass},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &doctorSection{}
			tc.run.record(s)
			covered := 0
			for _, row := range s.rows {
				if row.outcome != tc.want {
					t.Fatalf("row %q is %d, want %d", row.label, row.outcome, tc.want)
				}
				covered += row.covers
			}
			if covered != len(doctorKernelChecks) {
				t.Fatalf("rows cover %d checks, want %d", covered, len(doctorKernelChecks))
			}
		})
	}
}

// An interrupted doctor never reaches its deferred removal; the next doctor sweeps what it left
// behind, and only doctor's own names that are old enough not to belong to a doctor running now.
func TestDoctorFixtureBaseSweepsStaleFixtures(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	base := doctorFixtureBase()
	if base == "" {
		t.Fatal("no fixture base")
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, name := range []string{"coop-doctor-1", "coop-doctor-1-clone", "coop-doctor-2", "other"} {
		if err := os.MkdirAll(filepath.Join(base, name, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if name != "coop-doctor-2" {
			if err := os.Chtimes(filepath.Join(base, name), old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	if doctorFixtureBase() != base {
		t.Fatal("fixture base moved")
	}
	for name, want := range map[string]bool{"coop-doctor-1": false, "coop-doctor-1-clone": false, "coop-doctor-2": true, "other": true} {
		if got := pathExists(filepath.Join(base, name)); got != want {
			t.Errorf("%s exists = %v, want %v", name, got, want)
		}
	}
}

// Doctor's checks run in its own project, so they pass beside settings that stop every launch in the
// person's. It says so with the whole error: a project.yaml's line numbers come after its first line.
func TestDoctorNamesWhatStopsEveryLaunchHere(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	projectFile, mcpFile := filepath.Join(repo, ".agent", "project.yaml"), filepath.Join(t.TempDir(), "mcp.json")
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{ConfigDir: t.TempDir(), MCPFile: mcpFile}
	write(projectFile, "box:\n  egress: filtered\n")
	write(mcpFile, `{"mcpServers": {}}`)
	if problems := launchProblems(cfg, repo); len(problems) != 0 {
		t.Fatalf("a project that starts boxes has problems %v", problems)
	}
	write(projectFile, "box:\n  egress: filtered\n  nope: 1\n")
	write(mcpFile, "{bad")
	report := &doctorReport{}
	report.section(sectionClone).pass("ok")
	reportLaunchProblems(report, launchProblems(cfg, repo))
	noteLowDisks(report, "/home/me", "", func(string) (uint64, int64, error) {
		return 1, 1_200_000_000, nil
	})
	var code int
	out := captureStderr(t, func() { code = report.print() })
	assertDoctorLayout(t, out)
	for _, want := range []string{"⚠ No box can start here", ".agent/project.yaml", `line 3: unknown setting "nope"`, mcpFile, "Only 1.2 GB free on the disk"} {
		if !strings.Contains(out, want) {
			t.Errorf("the report lacks %q:\n%s", want, out)
		}
	}
	// They are about this computer, not the isolation doctor measures, so the verdict stays.
	if code != 0 || !strings.Contains(out, "All 1 checks passed") {
		t.Errorf("the notes moved the verdict (exit %d):\n%s", code, out)
	}
	if launchProblems(cfg, "") == nil {
		t.Error("a broken mcp.json stops launches everywhere, but outside a project doctor said nothing")
	}
}

// On Linux, Docker's data can be on a disk of its own, which fills up while the home disk does not.
func TestDoctorNotesTheDiskThatHoldsDockersData(t *testing.T) {
	const home, data = "/home/me", "/data/docker"
	type disk struct {
		device uint64
		free   int64
	}
	full, other, roomy := disk{1, 1e9}, disk{2, 2e9}, disk{1, 5e11}
	const homeNote = "Only 1.0 GB free on the disk that holds your home folder"
	for name, test := range map[string]struct {
		disks map[string]disk
		want  []string
	}{
		"only Docker's disk is full": {map[string]disk{home: roomy, data: other}, []string{"Only 2.0 GB free on the disk that holds Docker's data in /data/docker"}},
		"both disks are full":        {map[string]disk{home: full, data: other}, []string{homeNote, "Only 2.0 GB free on the disk that holds Docker's data in /data/docker"}},
		"one full disk holds both":   {map[string]disk{home: full, data: {1, 9e8}}, []string{homeNote}}, // free space moved between the two reads
		"Docker's disk is unknown":   {map[string]disk{home: full}, []string{homeNote}},
		"both disks have room":       {map[string]disk{home: roomy, data: {2, 5e11}}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			report := &doctorReport{}
			noteLowDisks(report, home, data, func(path string) (uint64, int64, error) {
				disk, ok := test.disks[path]
				if !ok {
					return 0, 0, fs.ErrNotExist
				}
				return disk.device, disk.free, nil
			})
			var got []string
			for _, section := range report.sections {
				for _, row := range section.rows {
					got = append(got, row.label)
				}
			}
			if !slices.Equal(got, test.want) {
				t.Errorf("notes = %q, want %q", got, test.want)
			}
		})
	}
}

func TestMeasureDiskNamesTheDevice(t *testing.T) {
	root := t.TempDir()
	first, free, err := measureDisk(root)
	if err != nil || free <= 0 {
		t.Fatalf("measureDisk = %d bytes, %v", free, err)
	}
	inside := filepath.Join(root, "inside")
	if err := os.Mkdir(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	if second, _, err := measureDisk(inside); err != nil || second != first {
		t.Fatalf("a folder on the same disk has device %d, want %d: %v", second, first, err)
	}
	if _, _, err := measureDisk(filepath.Join(root, "absent")); err == nil {
		t.Fatal("a missing folder was measured")
	}
}

// A daemon in a virtual machine names a folder of that machine, not one to measure here.
func TestDoctorMeasuresDockersDataOnlyOnThisKernel(t *testing.T) {
	info := containerruntime.DockerInfo{KernelVersion: "6.8.0-45-generic", DockerRootDir: "/data/docker"}
	for _, test := range []struct{ kernel, root, want string }{
		{"6.8.0-45-generic", "/data/docker", "/data/docker"},
		{"6.8.0-49-generic", "/data/docker", ""},
		{"6.8.0-45-generic", "", ""},
		{"6.8.0-45-generic", "docker", ""},
	} {
		info.DockerRootDir = test.root
		if got := dockerDataOnKernel(info, test.kernel); got != test.want {
			t.Errorf("dockerDataOnKernel(%q, %q) = %q, want %q", test.root, test.kernel, got, test.want)
		}
	}
}

// Doctor's checks run two at a time, so no more than two boxes do, and an interrupt starts none of
// the checks that wait.
func TestDoctorRunsTwoChecksAtOnceUntilInterrupted(t *testing.T) {
	ctx, interrupt := context.WithCancel(context.Background())
	defer interrupt()
	var started [5]atomic.Bool
	var running atomic.Int32
	both := make(chan struct{})
	check := func(i int, body func()) func() {
		return func() {
			started[i].Store(true)
			if running.Add(1) > doctorBoxes {
				t.Error("more checks ran at once than doctorBoxes")
			}
			body()
			running.Add(-1)
		}
	}
	meet := func() {
		select {
		case <-both:
		case <-time.After(10 * time.Second):
			t.Error("the first two checks did not run side by side")
		}
	}
	runDoctorChecks(ctx, []func(){
		check(0, meet),
		check(1, func() { close(both) }),
		check(2, func() { <-ctx.Done() }), // holds its place until the interrupt, so check 4 waits
		check(3, interrupt),
		check(4, func() {}),
	})
	if running.Load() != 0 {
		t.Error("runDoctorChecks returned before its checks ended")
	}
	for i := range started {
		if got, want := started[i].Load(), i < 4; got != want {
			t.Errorf("check %d started: %t, want %t", i, got, want)
		}
	}
}

// A project set up before setup listed build folders learns the line its box needs, beside the verdict.
func TestDoctorNamesAMissingPrivateFolder(t *testing.T) {
	repo := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("Cargo.toml", "")
	for body, want := range map[string]bool{"box:\n  egress: filtered\n": true, "box:\n  private: [target]\n": false} {
		write(project.File, body)
		report := &doctorReport{}
		report.section(sectionClone).pass("ok")
		reportProjectSetup(report, repo)
		var code int
		out := captureStderr(t, func() { code = report.print() })
		if got := strings.Contains(out, "Add private: [target] under box in .agent/project.yaml."); got != want || code != 0 {
			t.Errorf("with %q the line is shown: %v, want %v (exit %d):\n%s", body, got, want, code, out)
		}
	}
}
