package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/networkstate"
	boxruntime "github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"github.com/AndrewDryga/coop/internal/ui"
)

// The approved `coop doctor` reports. Rendering is a pure function of what the probes measured,
// so these run the REAL header, sections, rows and verdict against recorded evidence — no
// container runtime, and no fixture that could quietly disagree with the arithmetic.

// doctorEvidence is one run's measurements: the verdict per check id, plus the few values the
// host interprets rather than the probe.
type doctorEvidence struct {
	runtime    string
	image      string
	baseImage  string
	usingReal  bool
	hardened   bool
	filesystem box.FilesystemReport // the sandbox run's backend; "bpf" adds the spelling checks
	pids       string               // the cgroup value the box reported
	pidsConfig string               // what configuration asked for
	verdicts   map[string]string
	sandboxErr string // the sandbox probe produced nothing; this is why
	kernelErr  string // the kernel-only probe produced nothing; this is why
	taskErr    string // the task-channel probe produced nothing; this is why
	boxes      box.OrphanSurvey
	surveyErr  string
	leftovers  int                          // run folders killed runs left in the runfiles root
	kept       map[string]box.KeptRunFolder // why the daily cleanup kept them, by path
	settings   string                       // Coop's settings folder, for the sync note
	ssh        doctorSSHRun                 // what the SSH probe box and doctor's own agent reported
	sshKeys    []sshagent.AgentKey          // the person's agent
	sshErr     error                        // why the person's agent could not be read
	sshGrants  []networkstate.SSHGrant      // the project's approved box.ssh
	sshPending bool                         // the project's box.ssh waits for approval
}

// passingSSHRun is a box that saw only the allowed key and could not empty the agent.
func passingSSHRun() doctorSSHRun {
	return doctorSSHRun{version: "OpenSSH_9.2p1 Debian-2+deb12u3, OpenSSL 3.0.15 3 Sep 2024", answered: true, socket: true, checked: true,
		listed: []string{"SHA256:allowed"}, allowed: "SHA256:allowed", hidden: "SHA256:hidden", refused: true, kept: true}
}

// allPassed is the evidence of a healthy run on the shared image: every check ran and held.
func allPassed() doctorEvidence {
	verdicts := map[string]string{}
	for _, def := range doctorSecretChecks {
		verdicts[def.id] = "PASS"
	}
	for _, def := range doctorKernelChecks {
		verdicts[def.id] = "PASS"
	}
	for _, def := range doctorHostChecks {
		verdicts[def.id] = "PASS"
	}
	for _, def := range doctorCredentialChecks {
		verdicts[def.id] = "PASS"
	}
	for _, def := range doctorCloneChecks {
		verdicts[def.id] = "PASS"
	}
	verdicts["UID"] = "1000"
	verdicts["CAPS"] = "0000000000000000"
	verdicts["HOME"] = "writable"
	return doctorEvidence{
		runtime: "docker", image: "coop-box", baseImage: "coop-box",
		usingReal: true, hardened: true, pids: "4096", pidsConfig: "4096",
		verdicts: verdicts, ssh: passingSSHRun(),
		filesystem: box.FilesystemReport{Backend: "mounts", Reason: "Kernel protection needs the project on APFS (macOS) or ext4 or XFS (Linux)"},
		sshKeys:    []sshagent.AgentKey{{Fingerprint: "SHA256:mine", Type: "ED25519", Comment: "me@laptop"}},
	}
}

// render replays the evidence through the same header, sections and verdict a real run uses.
func (e doctorEvidence) render(t *testing.T) string {
	t.Helper()
	return captureStderr(t, func() {
		doctorHeader(e.runtime, e.image, e.baseImage, e.usingReal)
		report := &doctorReport{}
		secrets, host, offline, tasks, sshAccess, credentials, clone := report.doctorSections()
		if e.filesystem.Backend != "" {
			secrets.add(filesystemRow(e.filesystem))
		}
		if e.sandboxErr != "" {
			secrets.probeFailed("Could not run the sandbox checks", e.sandboxErr, len(doctorSecretChecks))
			host.unrun("Host access and privileges could not be checked", len(doctorHostChecks)+3)
		} else {
			for _, def := range doctorSecretChecks {
				secrets.record(def, e.verdicts[def.id] == "PASS")
			}
			for _, def := range doctorHostChecks {
				host.record(def, e.verdicts[def.id] == "PASS")
			}
			doctorCheckUID(host, e.verdicts["UID"], e.usingReal)
			doctorCheckCaps(host, e.verdicts["CAPS"], e.hardened)
			doctorCheckPids(host, e.pids, e.hardened, e.pidsConfig)
			if e.filesystem.Backend == "bpf" {
				kernelSpellingRun{results: e.verdicts, failure: e.kernelErr, kernel: true}.record(secrets)
			}
		}
		offline.pass("Offline mode leaves only the loopback interface")
		switch {
		case e.taskErr != "":
			tasks.probeFailed("Could not run the task-channel checks", e.taskErr, doctorTaskChecks)
		case !e.usingReal:
			tasks.skip("Task channel not checked", "", doctorTaskChecks)
		default:
			tasks.pass("The task channel exposes only its 8 task tools")
			tasks.pass("Calls outside the task tools are refused")
			tasks.pass("Changes to a task held by another process are refused")
			tasks.pass("The assigned task can be updated")
		}
		doctorCheckSSH(sshAccess, e.hardened, e.usingReal, e.runtime, func() doctorSSHRun { return e.ssh })
		for _, def := range doctorCredentialChecks {
			credentials.record(def, e.verdicts[def.id] == "PASS")
		}
		doctorCheckHome(credentials, e.verdicts["HOME"], e.usingReal)
		for _, def := range doctorCloneChecks {
			clone.record(def, e.verdicts[def.id] == "PASS")
		}
		reportSSHHost(sshAccess, e.sshKeys, e.sshErr, e.sshGrants, e.sshPending, false, nil)
		reportSyncedSettings(report, e.settings)
		e.survey(report)
		report.print()
	})
}

// survey adds the read-only abandoned-box and leftover run folder findings, which sit outside the
// check tally, through the same renderers a real run uses.
func (e doctorEvidence) survey(report *doctorReport) {
	var err error
	if e.surveyErr != "" {
		err = errors.New(e.surveyErr)
	}
	reportOrphanSurvey(report, "docker", e.boxes, err)
	root := "/Users/me/.config/coop/runfiles"
	var leftovers []string
	for i := range e.leftovers {
		leftovers = append(leftovers, fmt.Sprintf("%s/coop-run-%d", root, 1000+i))
	}
	reportLeftoverRunFolders(report, "docker", root, leftovers, e.kept, nil)
}

func TestApprovedDoctorReports(t *testing.T) {
	alpine := func() doctorEvidence {
		e := allPassed()
		e.image, e.usingReal = "alpine", false
		// A first run pulls the stand-in, and kernel protection inspects an image before Docker would.
		e.filesystem = box.FilesystemReport{Backend: "mounts",
			Reason: "The box image is not on this Docker yet, so this launch uses mount-based filesystem protection"}
		delete(e.verdicts, "HOME")
		return e
	}
	// A settings folder in Dropbox whose rules.dropboxignore has a rule for it.
	dropbox := filepath.Join(t.TempDir(), "Dropbox")
	if err := os.MkdirAll(filepath.Join(dropbox, "coop"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dropbox, "rules.dropboxignore"), []byte("/coop/agents/*/credentials/*/*\n!/coop/agents/*/credentials/*/authority.json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		fixture  string
		evidence func() doctorEvidence
	}{
		{"18a-doctor-all-passed", allPassed},
		{"18b-doctor-alpine-fallback", alpine},
		{"18c-doctor-limits-not-applied", func() doctorEvidence {
			e := allPassed()
			e.runtime, e.hardened = "container", false
			e.filesystem = box.FilesystemReport{Backend: "mounts", Reason: "Kernel protection needs Docker or a ready Apple Container runtime"}
			return e
		}},
		{"18d-doctor-process-limit-disabled", func() doctorEvidence {
			e := allPassed()
			e.pidsConfig, e.pids = "0", ""
			return e
		}},
		{"18e-doctor-process-limit-unreadable", func() doctorEvidence {
			e := allPassed()
			e.pids = ""
			return e
		}},
		{"18f-doctor-root-user-fails", func() doctorEvidence {
			e := allPassed()
			e.image = "coop-atlas"
			e.verdicts["UID"] = "0"
			return e
		}},
		{"18g-doctor-abandoned-boxes", func() doctorEvidence {
			e := allPassed()
			e.boxes.Orphans = []box.OrphanBox{{ID: "42c96f112acd"}, {ID: "978b8129d20a"}}
			return e
		}},
		{"18h-doctor-unattributed-box", func() doctorEvidence {
			e := allPassed()
			e.boxes.Unattributed = []string{"42c96f112acd"}
			return e
		}},
		{"18n-doctor-other-host-boxes", func() doctorEvidence {
			e := allPassed()
			e.boxes.OtherHost = []string{"5d1e0a7c93b2", "8f3b61c2d4e7"}
			e.boxes.OtherHostProjects = []string{"coop-shop-1a2b3c4d-run-5e6f7a8b"}
			return e
		}},
		{"18o-doctor-host-id-unreadable", func() doctorEvidence {
			e := allPassed()
			path := "/Users/me/.local/state/coop/host-id.json"
			e.boxes.HostError = &box.HostIDError{Err: errors.New(path + " holds no host id this co:op can read"),
				// The fix a real run gives for a file that exists but holds no id (readOrCreateHostID).
				Fix: "Once no co:op runs on this computer, delete " + path + ". co:op then makes a new id."}
			e.boxes.Unattributed = []string{"42c96f112acd"}
			return e
		}},
		{"18i-doctor-orphan-survey-failed", func() doctorEvidence {
			e := allPassed()
			e.surveyErr = "Docker did not respond before the check timed out."
			return e
		}},
		{"18j-doctor-task-probe-failed", func() doctorEvidence {
			e := allPassed()
			e.taskErr = "The task channel did not respond."
			return e
		}},
		{"18k-doctor-sandbox-probe-failed", func() doctorEvidence {
			e := allPassed()
			e.sandboxErr = "The container could not start: permission denied."
			return e
		}},
		{"18p-doctor-leftover-run-folders", func() doctorEvidence {
			e := allPassed()
			e.leftovers = 1256
			return e
		}},
		{"18t-doctor-leftover-run-folder", func() doctorEvidence {
			e := allPassed()
			e.leftovers = 1
			return e
		}},
		{"18u-doctor-kept-run-folders", func() doctorEvidence {
			e := allPassed()
			e.leftovers = 4
			root := "/Users/me/.config/coop/runfiles/"
			e.kept = map[string]box.KeptRunFolder{
				root + "coop-run-1000": {Path: root + "coop-run-1000", Box: "coop-box-1a2b", Workspace: "/Users/me/old-project"},
				root + "coop-run-1001": {Path: root + "coop-run-1001", Error: "unlinkat " + root + "coop-run-1001/locked/file: permission denied"},
				root + "coop-run-1002": {Path: root + "coop-run-1002"},
			}
			return e
		}},
		{"18v-doctor-settings-synced-by-rules", func() doctorEvidence {
			e := allPassed()
			e.settings = filepath.Join(dropbox, "coop")
			return e
		}},
		{"18w-doctor-settings-synced", func() doctorEvidence {
			e := allPassed()
			e.settings = "/Users/me/Dropbox/coop"
			e.leftovers = 1
			return e
		}},
		{"18x-doctor-kernel-protection-note", func() doctorEvidence {
			e := allPassed()
			e.filesystem = box.FilesystemReport{Backend: "bpf",
				Reason: "The protection helper runs without AppArmor. To confine it, run: coop setup apparmor"}
			return e
		}},
		{"18y-doctor-ssh-no-agent-pending", func() doctorEvidence {
			e := allPassed()
			e.sshKeys, e.sshErr, e.sshPending = nil, sshagent.ErrNoAgent, true
			return e
		}},
		{"18z-doctor-ssh-old-client", func() doctorEvidence {
			e := allPassed()
			e.ssh.version = "OpenSSH_8.4p1 Debian-5+deb11u3, OpenSSL 1.1.1w  11 Sep 2023"
			e.sshGrants = []networkstate.SSHGrant{{Host: "github.com", Port: 22, UseKey: "SHA256:gone"}}
			return e
		}},
		{"18z1-doctor-ssh-no-client", func() doctorEvidence {
			e := allPassed()
			e.ssh = doctorSSHRun{version: "sh: 1: ssh: not found", answered: true}
			e.sshKeys = nil
			return e
		}},
		{"18z2-doctor-ssh-agent-exposed", func() doctorEvidence {
			e := allPassed()
			e.ssh.listed = []string{"SHA256:allowed", "SHA256:hidden"}
			e.ssh.removed, e.ssh.kept, e.ssh.refused = true, false, false
			e.sshErr = errors.New("dial unix /private/tmp/ssh-agent.sock: connect: connection refused")
			return e
		}},
		{"18q-doctor-kernel-protection", func() doctorEvidence {
			e := allPassed()
			e.filesystem = box.FilesystemReport{Backend: "bpf"}
			return e
		}},
		{"18r-doctor-kernel-spelling-exposed", func() doctorEvidence {
			e := allPassed()
			e.filesystem = box.FilesystemReport{Backend: "bpf"}
			e.verdicts["kernel.unicode"] = "FAIL"
			return e
		}},
		{"18s-doctor-kernel-probe-failed", func() doctorEvidence {
			e := allPassed()
			e.filesystem = box.FilesystemReport{Backend: "bpf"}
			e.kernelErr = "The container could not start: permission denied."
			return e
		}},
	}
	for _, tc := range cases {
		t.Run(tc.fixture, func(t *testing.T) {
			out := tc.evidence().render(t)
			assertDoctorLayout(t, out)
			assertApprovedOutput(t, tc.fixture, out)
		})
	}
}

// assertDoctorLayout fails on the spacing a person reads as mess: two blank lines in a row, a
// column-zero line glued to the line above it, and a row that runs straight into the block (a
// reason, remedy or closing sentence) of the row before it. Lines directly under a row are its
// evidence or context and may be followed by the next row.
func assertDoctorLayout(t *testing.T, out string) {
	t.Helper()
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	// A row starts two spaces in: a check, or a context line such as the filesystem backend.
	isRow := func(line string) bool {
		return strings.HasPrefix(line, "  ") && len(line) > 2 && line[2] != ' '
	}
	for i := 1; i < len(lines); i++ {
		line, above := lines[i], lines[i-1]
		switch {
		case line == "" && above == "":
			t.Errorf("line %d: two blank lines in a row\n%s", i+1, out)
		case line != "" && !strings.HasPrefix(line, " ") && above != "":
			t.Errorf("line %d: %q follows %q without a blank line\n%s", i+1, line, above, out)
		case isRow(line):
			for j := i - 1; j >= 0 && !isRow(lines[j]) && strings.HasPrefix(lines[j], " "); j-- {
				if lines[j-1] == "" {
					t.Errorf("line %d: %q runs into the block above it\n%s", i+1, line, out)
					break
				}
			}
		}
	}
}

// The two refusals that stop a run before any check: no runtime to check on, and no temporary
// project to check against.
func TestApprovedDoctorRefusals(t *testing.T) {
	t.Run("18l-doctor-no-runtime", func(t *testing.T) {
		clearDockerSelection(t)
		bin := t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)
		a := &app{cfg: &config.Config{}, rt: boxruntime.Runtime{Name: "docker"}, rtSet: true}
		var code int
		var err error
		out := captureStderr(t, func() {
			code, err = a.cmdDoctor(nil)
		})
		if code != 1 || !errors.Is(err, ui.ErrReported) {
			t.Fatalf("doctor runtime refusal=%d %v", code, err)
		}
		assertApprovedOutput(t, "18l-doctor-no-runtime", out)
	})
	t.Run("actual fixture allocation refusal", func(t *testing.T) {
		bin := t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		repo := evalTestRepo(t)
		tmp := filepath.Join(t.TempDir(), "not-a-directory")
		if err := os.WriteFile(tmp, []byte("kept"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)
		t.Setenv("TMPDIR", tmp)
		t.Setenv("XDG_STATE_HOME", tmp) // the fixture's first home; the temp folder is its fallback
		a := &app{cfg: &config.Config{RepoOverride: repo}, rt: boxruntime.Runtime{Name: "docker"}, rtSet: true}
		var code int
		var err error
		out := captureStderr(t, func() { code, err = a.cmdDoctor(nil) })
		if code != 1 || !errors.Is(err, ui.ErrReported) || !strings.Contains(out, "Could not prepare the isolation checks") || !strings.Contains(out, "not a directory") || !strings.Contains(out, "Fix the temporary-directory permissions") {
			t.Fatalf("doctor allocation refusal=%d %v\n%s", code, err, out)
		}
	})
	t.Run("18m-doctor-fixture-failed", func(t *testing.T) {
		out := captureStderr(t, func() {
			failBlock("Could not prepare the isolation checks",
				"Could not create a temporary project: permission denied.",
				"Fix the temporary-directory permissions, then run coop doctor again.")
		})
		assertApprovedOutput(t, "18m-doctor-fixture-failed", out)
	})
}
