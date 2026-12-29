package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Exercise the actual installer, including verification and extraction, without reaching the
// network, a real runtime, the user's binary directory or their shell startup files.
func TestInstallSetupOutcome(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	for _, tc := range []struct {
		name, build, doctor, calls string
		ok, signed, noDocker       bool
	}{
		{"build fails", "23", "0", "build --egress open\n", false, false, false},
		{"doctor fails", "0", "24", "build --egress open\ndoctor\n", false, false, false},
		{"ready", "0", "0", "build --egress open\ndoctor\n", true, false, false},
		{"ready with signed release and Zsh", "0", "0", "build --egress open\ndoctor\n", true, true, false},
		{"signed Zsh with absent shell files", "0", "0", "build --egress open\ndoctor\n", true, true, false},
		{"Apple Container", "0", "0", "build --egress open\ndoctor\n", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			rcFiles := map[string]string{}
			for _, rc := range []string{".zshrc", ".bashrc", ".bash_profile", ".profile", ".zprofile"} {
				if tc.signed && tc.name != "signed Zsh with absent shell files" {
					body := "# existing user file " + rc + "\nexport USER_SETTING=kept\n"
					rcFiles[rc] = body
					if err := os.WriteFile(filepath.Join(root, rc), []byte(body), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			bin := installerFixture(t, root)
			runtime := "docker"
			if tc.noDocker {
				runtime = "container"
			}
			writeFixture(t, filepath.Join(bin, runtime), "#!/bin/sh\nexit 97\n", 0o755)
			shell := "/bin/sh"
			if tc.signed {
				writeFixture(t, filepath.Join(bin, "cosign"), "#!/bin/sh\ntest \"$1\" = verify-blob\n", 0o755)
				shell = "/bin/zsh"
			}
			calls := filepath.Join(root, "calls")
			installed := filepath.Join(root, "installed", "coop")
			cmd := exec.Command(sh, "./install.sh")
			cmd.Env = []string{"PATH=" + bin, "HOME=" + root, "TMPDIR=" + root, "SHELL=" + shell,
				"COOP_VERSION=v9.9.9", "COOP_NO_BUILD=0", "COOP_BIN_DIR=" + filepath.Dir(installed),
				"TEST_ROOT=" + root, "TEST_CALLS=" + calls, "TEST_BUILD_EXIT=" + tc.build, "TEST_DOCTOR_EXIT=" + tc.doctor}
			out, err := cmd.CombinedOutput()
			for _, rc := range []string{".zshrc", ".bashrc", ".bash_profile", ".profile", ".zprofile"} {
				got, readErr := os.ReadFile(filepath.Join(root, rc))
				if want, present := rcFiles[rc]; present {
					if readErr != nil || string(got) != want {
						t.Errorf("installer changed %s: %q %v", rc, got, readErr)
					}
				} else if !os.IsNotExist(readErr) {
					t.Errorf("installer created missing %s: %q %v", rc, got, readErr)
				}
			}
			if (err == nil) != tc.ok {
				t.Errorf("installer success = %v, want %v: %v\n%s", err == nil, tc.ok, err, out)
			}
			if got, err := os.ReadFile(calls); err != nil || string(got) != tc.calls {
				t.Errorf("setup calls = %q, want %q: %v\n%s", got, tc.calls, err, out)
			}
			footer := "\nDone. Now run in any repo:\n\n" +
				"  coop claude   # start a sandboxed agent\n\n" +
				"For more information:\n\n  coop help\n"
			if strings.Contains(string(out), "Done.") != tc.ok || (tc.ok && !strings.Contains(string(out), footer)) {
				t.Errorf("final success must match setup outcome:\n%s", out)
			}
			for _, want := range []string{
				"Installing co:op 9.9.9\n  Downloading coop_9.9.9_linux_amd64.tar.gz…\n\n",
				"  ✓ Download checksum verified\n",
				fmt.Sprintf("  ✓ Installed %s (fixture)\n", installed),
			} {
				if !strings.Contains(string(out), want) {
					t.Errorf("installer output is missing %q:\n%s", want, out)
				}
			}
			if tc.build == "0" && !strings.Contains(string(out), "sessions will reconnect with the new image.\n\nChecking the co:op box") {
				t.Errorf("build and doctor output need a blank line between sections:\n%s", out)
			}
			if tc.noDocker && strings.Contains(string(out), "Install and start Docker") {
				t.Errorf("Apple-only setup must accept the available runtime:\n%s", out)
			}
			if tc.signed {
				completion := "\nZsh completion (optional)\n\n" +
					"  co:op does not edit your shell files. Run once:\n\n" +
					"    mkdir -p ~/.config/coop\n" +
					"    coop completion zsh > ~/.config/coop/completion.zsh\n\n" +
					"  Then add this to ~/.zshrc, after your compinit line:\n\n" +
					"    source ~/.config/coop/completion.zsh\n\n" +
					"  Spelling correction stays on everywhere; only co:op's own arguments are exempt.\n"
				if !strings.Contains(string(out), completion) || !strings.Contains(string(out), "  ✓ Release signature verified with Cosign\n") {
					t.Errorf("signed Zsh setup output is incomplete or incorrectly spaced:\n%s", out)
				}
				if strings.Contains(string(out), "fpath[1]") {
					t.Error("installer directs Zsh to an unowned completion directory")
				}
				t.Logf("installer output:\n%s", out)
			} else if strings.Contains(string(out), "✓ Release signature verified") || strings.Contains(string(out), "Zsh completion") {
				t.Errorf("installer claims verification or guidance that did not apply:\n%s", out)
			}
			if !tc.ok && (!strings.Contains(string(out), "setup is incomplete") || !strings.Contains(string(out), "coop doctor")) {
				t.Errorf("failed setup needs an accurate recovery action:\n%s", out)
			}
			if tc.build != "0" && !strings.Contains(string(out), "Retry: coop build --egress open && coop doctor") {
				t.Errorf("failed image build needs its retry action:\n%s", out)
			}
			if got, err := os.ReadFile(installed); err != nil || string(got) != installStub {
				t.Errorf("installed binary was not preserved: %v", err)
			}
			if info, err := os.Stat(installed); err != nil || info.Mode().Perm() != 0o755 {
				t.Errorf("installed binary is not executable: %v", err)
			}
		})
	}
}

// The latest release installs without GitHub's API. A pinned version installs with or without the
// tag's v, since a release binary prints its version without one. A version with no release says so in one plain line, without curl's error, and
// installs nothing. Any other download failure, such as a server that stops answering, keeps curl's
// error and the URL that failed.
func TestInstallVersion(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	const missing = "No co:op release %s. Release tags look like v12.1.0.\n"
	for _, tc := range []struct{ version, refusal string }{
		{"", ""}, // the latest release, found although GitHub's API refuses: it limits each address
		{"9.9.9", ""},
		{"v9.9.9", ""},
		{"v0.0.0-qa", fmt.Sprintf(missing, "v0.0.0-qa")},
		{"9.9.8", fmt.Sprintf(missing, "v9.9.8")},
		{"v5.0.0", "curl: (22) The requested URL returned error: 500\n" +
			"Download failed: https://github.com/AndrewDryga/coop/releases/download/v5.0.0/coop_5.0.0_linux_amd64.tar.gz\n"},
		{"v4.0.0", "curl: (28) Operation too slow. Less than 1 bytes/sec transferred the last 60 seconds\n" +
			"Download failed: https://github.com/AndrewDryga/coop/releases/download/v4.0.0/coop_4.0.0_linux_amd64.tar.gz\n"},
	} {
		t.Run(tc.version, func(t *testing.T) {
			root := t.TempDir()
			bin := installerFixture(t, root)
			bindir := filepath.Join(root, "installed")
			cmd := exec.Command(sh, "./install.sh")
			cmd.Env = []string{"PATH=" + bin, "HOME=" + root, "TMPDIR=" + root, "SHELL=/bin/sh",
				"COOP_VERSION=" + tc.version, "COOP_NO_BUILD=1", "COOP_BIN_DIR=" + bindir, "TEST_ROOT=" + root}
			var stderr strings.Builder
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if tc.refusal == "" {
				got, readErr := os.ReadFile(filepath.Join(bindir, "coop"))
				if err != nil || readErr != nil || string(got) != installStub || !strings.HasPrefix(string(out), "Installing co:op 9.9.9\n") {
					t.Errorf("COOP_VERSION=%s: %v %v\n%s%s", tc.version, err, readErr, out, stderr.String())
				}
				return
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 || stderr.String() != tc.refusal {
				t.Errorf("COOP_VERSION=%s = %v with errors %q, want exit 1 with %q", tc.version, err, stderr.String(), tc.refusal)
			}
			if entries, err := os.ReadDir(bindir); !os.IsNotExist(err) || len(entries) > 0 {
				t.Errorf("a failed download installed %v into COOP_BIN_DIR (%v)", entries, err)
			}
		})
	}
}

// The version is outside input that goes into the download address, so the installer takes only the
// characters a release tag has: from a checksums file that names another path or holds two
// archives, and from COOP_VERSION.
func TestInstallRefusesAVersionThatIsNoReleaseTag(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	for _, tc := range []struct{ name, pinned, latest, shown string }{
		{"path in the checksums", "", "0  coop_9.9.9/../v9.9.8_linux_amd64.tar.gz\n", "v9.9.9/../v9.9.8"},
		{"parent folder in the checksums", "", "0  coop_.._linux_amd64.tar.gz\n", ".."},
		{"two archives in the checksums", "", "0  coop_9.9.9_linux_amd64.tar.gz\n0  coop_9.9.8_linux_amd64.tar.gz\n", "v9.9.99.9.8"},
		{"terminal codes in the checksums", "", "0  coop_9.9.9\x1b[2J_linux_amd64.tar.gz\n", "v9.9.9[2J"},
		{"path in COOP_VERSION", "v9.9.9/x", "", "v9.9.9/x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			bin := installerFixture(t, root)
			if tc.latest != "" {
				writeFixture(t, filepath.Join(root, "checksums"), tc.latest, 0o600)
			}
			bindir := filepath.Join(root, "installed")
			cmd := exec.Command(sh, "./install.sh")
			cmd.Env = []string{"PATH=" + bin, "HOME=" + root, "TMPDIR=" + root, "SHELL=/bin/sh",
				"COOP_VERSION=" + tc.pinned, "COOP_NO_BUILD=1", "COOP_BIN_DIR=" + bindir, "TEST_ROOT=" + root}
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if want := "Unexpected release version: " + tc.shown + "\n"; !errors.As(err, &exit) || exit.ExitCode() != 1 || string(out) != want {
				t.Errorf("exit %v with %q, want exit 1 with only %q", err, out, want)
			}
		})
	}
}

// Alpine and other small systems ship wget and no curl. The installer finds the latest release,
// installs it and reports failures the same way with either one, and names what is missing on a
// system that has neither, or no tar.
func TestInstallWithoutCurl(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	const release = "https://github.com/AndrewDryga/coop/releases/download/"
	for _, tc := range []struct{ name, version, remove, refusal string }{
		{"latest release", "", "", ""},
		{"no such release", "v9.9.8", "", "No co:op release v9.9.8. Release tags look like v12.1.0.\n"},
		{"server error", "v5.0.0", "", "2026-12-28 13:00:00 ERROR 500: Nope.\n" +
			"Download failed: " + release + "v5.0.0/coop_5.0.0_linux_amd64.tar.gz\n"},
		{"stalled server", "v4.0.0", "", "HTTP request sent, awaiting response... Read error (Connection timed out) in headers.\n" +
			"Download failed: " + release + "v4.0.0/coop_4.0.0_linux_amd64.tar.gz\n"},
		{"no wget either", "", "wget", "curl or wget is needed to download co:op. Install one of them, then try again.\n"},
		{"no tar", "", "tar", "tar is needed to unpack co:op. Install it, then try again.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			bin := installerFixture(t, root)
			if err := os.Rename(filepath.Join(bin, "curl"), filepath.Join(bin, "wget")); err != nil {
				t.Fatal(err)
			}
			if tc.remove != "" {
				if err := os.Remove(filepath.Join(bin, tc.remove)); err != nil {
					t.Fatal(err)
				}
			}
			bindir := filepath.Join(root, "installed")
			cmd := exec.Command(sh, "./install.sh")
			cmd.Env = []string{"PATH=" + bin, "HOME=" + root, "TMPDIR=" + root, "SHELL=/bin/sh",
				"COOP_VERSION=" + tc.version, "COOP_NO_BUILD=1", "COOP_BIN_DIR=" + bindir, "TEST_ROOT=" + root}
			var stderr strings.Builder
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if tc.refusal == "" {
				got, readErr := os.ReadFile(filepath.Join(bindir, "coop"))
				if err != nil || readErr != nil || string(got) != installStub {
					t.Errorf("install with wget: %v %v\n%s%s", err, readErr, out, stderr.String())
				}
				return
			}
			if _, statErr := os.Stat(bindir); err == nil || !os.IsNotExist(statErr) || stderr.String() != tc.refusal {
				t.Errorf("exit %v, install folder %v, errors %q; want a refusal with %q", err, statErr, stderr.String(), tc.refusal)
			}
		})
	}
}

// A BusyBox wget built with its own TLS code accepts any certificate and only prints a note, so the
// checksums it fetches prove nothing. The installer stops at the first such download.
func TestInstallRefusesAWgetThatChecksNoCertificates(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	for _, version := range []string{"", "v9.9.9", "v9.9.8"} {
		root := t.TempDir()
		bin := installerFixture(t, root)
		real := filepath.Join(bin, "real", "wget")
		if err := errors.Join(os.Mkdir(filepath.Dir(real), 0o755), os.Rename(filepath.Join(bin, "curl"), real)); err != nil {
			t.Fatal(err)
		}
		writeFixture(t, filepath.Join(bin, "wget"), "#!/bin/sh\necho 'wget: note: TLS certificate validation not implemented' >&2\nexec "+real+" \"$@\"\n", 0o755)
		bindir := filepath.Join(root, "installed")
		cmd := exec.Command(sh, "./install.sh")
		cmd.Env = []string{"PATH=" + bin, "HOME=" + root, "TMPDIR=" + root, "SHELL=/bin/sh",
			"COOP_VERSION=" + version, "COOP_NO_BUILD=1", "COOP_BIN_DIR=" + bindir, "TEST_ROOT=" + root}
		var stderr strings.Builder
		cmd.Stderr = &stderr
		err := cmd.Run()
		const want = "This wget does not check HTTPS certificates, so the download cannot be trusted. Install curl, then try again.\n"
		if _, statErr := os.Stat(bindir); err == nil || !os.IsNotExist(statErr) || stderr.String() != want {
			t.Errorf("COOP_VERSION=%s: exit %v, install folder %v, errors %q; want a refusal with %q", version, err, statErr, stderr.String(), want)
		}
	}
}

// A wget without the time limits prints its usage, whose last line says nothing about the problem.
func TestInstallNamesAWgetWithoutTimeLimits(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	for name, message := range map[string]string{
		"GNU":     "wget: invalid option -- 'T'\nUsage: wget [OPTION]... [URL]...\n\nTry `wget --help' for more options.",
		"BusyBox": "wget: unrecognized option: T\nBusyBox v1.37.0 (2026-01-01) multi-call binary.\n\nUsage: wget [-cqS] [-O FILE] URL...\n\n\t-O FILE\tSave to FILE ('-' for stdout)",
		"Toybox":  "wget: Unknown option 'T' (see \"wget --help\")",
	} {
		for _, version := range []string{"", "v9.9.9"} {
			root := t.TempDir()
			bin := installerFixture(t, root)
			if err := os.Remove(filepath.Join(bin, "curl")); err != nil {
				t.Fatal(err)
			}
			writeFixture(t, filepath.Join(bin, "wget"), "#!/bin/sh\ncat >&2 <<'EOF'\n"+message+"\nEOF\nexit 1\n", 0o755)
			bindir := filepath.Join(root, "installed")
			cmd := exec.Command(sh, "./install.sh")
			cmd.Env = []string{"PATH=" + bin, "HOME=" + root, "TMPDIR=" + root, "SHELL=/bin/sh",
				"COOP_VERSION=" + version, "COOP_NO_BUILD=1", "COOP_BIN_DIR=" + bindir, "TEST_ROOT=" + root}
			var stderr strings.Builder
			cmd.Stderr = &stderr
			err := cmd.Run()
			const want = "This wget does not accept -T and -t, which stop a stalled download. Install curl, then try again.\n"
			if _, statErr := os.Stat(bindir); err == nil || !os.IsNotExist(statErr) || stderr.String() != want {
				t.Errorf("%s, COOP_VERSION=%q: exit %v, install folder %v, errors %q; want %q", name, version, err, statErr, stderr.String(), want)
			}
		}
	}
}

// Only wget's own note is that refusal. A server picks its redirect addresses, and wget prints those.
func TestInstallIgnoresTheCertificateNoteInAnAddress(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	root := t.TempDir()
	bin := installerFixture(t, root)
	real := filepath.Join(bin, "real", "wget")
	if err := errors.Join(os.Mkdir(filepath.Dir(real), 0o755), os.Rename(filepath.Join(bin, "curl"), real)); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(bin, "wget"), "#!/bin/sh\necho 'Location: https://example.test/wget: note: TLS certificate validation not implemented [following]' >&2\nexec "+real+" \"$@\"\n", 0o755)
	bindir := filepath.Join(root, "installed")
	cmd := exec.Command(sh, "./install.sh")
	cmd.Env = []string{"PATH=" + bin, "HOME=" + root, "TMPDIR=" + root, "SHELL=/bin/sh",
		"COOP_VERSION=v9.9.9", "COOP_NO_BUILD=1", "COOP_BIN_DIR=" + bindir, "TEST_ROOT=" + root}
	out, err := cmd.CombinedOutput()
	if got, readErr := os.ReadFile(filepath.Join(bindir, "coop")); err != nil || readErr != nil || string(got) != installStub {
		t.Errorf("install = %v, %v\n%s", err, readErr, out)
	}
}

// The installer asks for the build of this machine, not of the process that runs it: a terminal under
// Rosetta reports x86_64 on Apple silicon. An unsupported machine is named, with what co:op supports,
// before any download.
func TestInstallPicksTheMachinesBuild(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	const intelMac = "echo 'sysctl: unknown oid' >&2; exit 1"
	for _, tc := range []struct{ name, system, machine, sysctl, want string }{
		{"Apple silicon", "Darwin", "arm64", "echo 0", "Downloading coop_9.9.9_darwin_arm64.tar.gz"},
		{"Rosetta terminal", "Darwin", "x86_64", "echo 1", "Downloading coop_9.9.9_darwin_arm64.tar.gz"},
		{"Intel Mac", "Darwin", "x86_64", intelMac, "Downloading coop_9.9.9_darwin_amd64.tar.gz"},
		{"ARM Linux", "Linux", "aarch64", "exit 97", "Downloading coop_9.9.9_linux_arm64.tar.gz"},
		{"32-bit ARM", "Linux", "armv7l", "exit 97", "Unsupported architecture: armv7l. co:op supports x86-64 and ARM64.\n"},
		{"Git Bash", "MINGW64_NT-10.0", "x86_64", "exit 97", "Unsupported operating system: mingw64_nt-10.0. co:op supports Linux and macOS.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			bin := installerFixture(t, root)
			writeFixture(t, filepath.Join(bin, "uname"), "#!/bin/sh\ncase \"$1\" in -s) echo "+tc.system+";; -m) echo "+tc.machine+";; esac\n", 0o755)
			writeFixture(t, filepath.Join(bin, "sysctl"), "#!/bin/sh\n"+tc.sysctl+"\n", 0o755)
			cmd := exec.Command(sh, "./install.sh")
			cmd.Env = []string{"PATH=" + bin, "HOME=" + root, "TMPDIR=" + root, "SHELL=/bin/sh",
				"COOP_VERSION=v9.9.9", "COOP_NO_BUILD=1", "COOP_BIN_DIR=" + filepath.Join(root, "installed"), "TEST_ROOT=" + root}
			// The fixture release has only the Linux x86-64 archive, so each run stops at its download.
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), tc.want) || strings.Contains(string(out), "unknown oid") {
				t.Errorf("exit %v, want output with %q:\n%s", err, tc.want, out)
			}
		})
	}
}

// What the installer says once the download is verified matches what the person can run: a folder it
// cannot write names the way out, a binary that does not start replaces nothing, and an older coop
// earlier on PATH, such as Homebrew's, is named, since every command would still run that one.
func TestInstallReportsAnUnusableResult(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	const other = "Your PATH finds another coop first: "
	for _, tc := range []struct {
		name, earlier, want string
		kept                string // the coop a failed install leaves in place; none when empty
		arrange             func(t *testing.T, root, bindir string)
		ok                  bool
	}{
		{name: "folder cannot be created", want: "Set COOP_BIN_DIR to a folder you can write to, then try again.\n",
			arrange: func(t *testing.T, _, bindir string) {
				writeFixture(t, filepath.Dir(bindir), "a file, not a folder", 0o644)
			}},
		{name: "destination is a folder", want: "is a folder",
			arrange: func(t *testing.T, _, bindir string) {
				dir := filepath.Join(bindir, "coop")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, filepath.Join(dir, "mine"), "keep", 0o644)
				t.Cleanup(func() {
					if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != "mine" {
						t.Errorf("changed the destination folder: %v, %v", entries, err)
					}
				})
			}},
		{name: "folder is read-only", want: "Set COOP_BIN_DIR to a folder you can write to, then try again.\n",
			arrange: func(t *testing.T, _, bindir string) {
				if os.Geteuid() == 0 {
					t.Skip("root writes to a read-only folder")
				}
				if err := errors.Join(os.MkdirAll(bindir, 0o755), os.Chmod(bindir, 0o555)); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "binary does not run", want: "but it does not run on this system.",
			arrange: func(t *testing.T, root, _ string) { installerRelease(t, root, "#!/bin/sh\nexit 126\n") }},
		{name: "update does not run", want: "Nothing was installed or replaced.", kept: "a working old coop",
			arrange: func(t *testing.T, root, bindir string) {
				if err := os.MkdirAll(bindir, 0o755); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, filepath.Join(bindir, "coop"), "a working old coop", 0o755)
				installerRelease(t, root, "#!/bin/sh\nexit 126\n")
			}},
		{name: "older coop first", earlier: "echo old", want: other, ok: true},
		{name: "same coop first", earlier: "echo fixture", ok: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			bin := installerFixture(t, root)
			bindir := filepath.Join(root, "home", "bin")
			if tc.arrange != nil {
				tc.arrange(t, root, bindir)
			}
			if tc.earlier != "" {
				writeFixture(t, filepath.Join(bin, "coop"), "#!/bin/sh\n"+tc.earlier+"\n", 0o755)
			}
			cmd := exec.Command(sh, "./install.sh")
			cmd.Env = []string{"PATH=" + bin + ":" + bindir, "HOME=" + root, "TMPDIR=" + root, "SHELL=/bin/sh",
				"COOP_VERSION=v9.9.9", "COOP_NO_BUILD=1", "COOP_BIN_DIR=" + bindir, "TEST_ROOT=" + root}
			out, err := cmd.CombinedOutput()
			if (err == nil) != tc.ok || !strings.Contains(string(out), tc.want) || strings.Contains(string(out), "Done.") != tc.ok {
				t.Errorf("exit %v, want success %t with %q:\n%s", err, tc.ok, tc.want, out)
			}
			if got, _ := os.ReadFile(filepath.Join(bindir, "coop")); !tc.ok && string(got) != tc.kept {
				t.Errorf("a failed install left %q as coop, want %q", got, tc.kept)
			}
			if left, _ := filepath.Glob(filepath.Join(bindir, ".coop.new.*")); len(left) > 0 {
				t.Errorf("staging files left behind: %v", left)
			}
			if tc.want != other && strings.Contains(string(out), other) {
				t.Errorf("a harmless coop on PATH was reported:\n%s", out)
			}
		})
	}
}

// Ctrl-C or a closed terminal leaves no file of the installer behind, neither its temporary folder
// during the download nor the staged copy in the install folder. dash, which is sh on Debian and
// Ubuntu, skips an EXIT trap when a signal ends the shell, so the script traps each signal too.
func TestInstallInterruptLeavesNoFiles(t *testing.T) {
	for _, shell := range []string{"sh", "dash", "bash"} {
		path, err := exec.LookPath(shell)
		if err != nil {
			continue
		}
		for _, tc := range []struct{ signal, during string }{
			{"INT", "curl"}, {"HUP", "curl"}, {"INT", "install"},
		} {
			t.Run(shell+"/"+tc.signal+" during "+tc.during, func(t *testing.T) {
				root := t.TempDir()
				bin := installerFixture(t, root)
				bindir := filepath.Join(root, "installed")
				// The fake command leaves a partial file where it writes, its last argument or the one
				// after -o, and notes the path: macOS's mktemp does not use TMPDIR. Then it signals the
				// installer's whole process group, as the terminal does.
				if err := os.RemoveAll(filepath.Join(bin, tc.during)); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, filepath.Join(bin, tc.during), `#!/bin/sh
prev= out=
for arg; do
  test "$prev" = -o && out=$arg
  prev=$arg
done
printf partial > "${out:-$prev}" && printf %s "${out:-$prev}" > "$TEST_ROOT/partial"
kill -`+tc.signal+` 0
sleep 5
`, 0o755)
				cmd := exec.Command(path, "./install.sh")
				cmd.Env = []string{"PATH=" + bin, "HOME=" + root, "TMPDIR=" + root, "SHELL=/bin/sh",
					"COOP_VERSION=v9.9.9", "COOP_NO_BUILD=1", "COOP_BIN_DIR=" + bindir, "TEST_ROOT=" + root}
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				out, err := cmd.CombinedOutput()
				if err == nil {
					t.Fatalf("an interrupted install succeeded:\n%s", out)
				}
				partial, err := os.ReadFile(filepath.Join(root, "partial"))
				if err != nil {
					t.Fatalf("%s never wrote its file: %v\n%s", tc.during, err, out)
				}
				left := string(partial)
				if tc.during == "curl" {
					left = filepath.Dir(left)
				}
				if _, err := os.Stat(left); !os.IsNotExist(err) {
					_ = os.RemoveAll(left)
					t.Errorf("interrupted install left %s (%v):\n%s", left, err, out)
				}
			})
		}
	}
}

// `curl | sh` runs what arrived. A script cut short at any line must fail and install nothing: cut
// after a complete command, it would otherwise install the binary, skip the rest and exit 0.
func TestInstallCutShortInstallsNothing(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	script, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, steps, ok := strings.Cut(string(script), "\natomic_install ")
	if !ok {
		t.Fatal("install.sh no longer calls atomic_install")
	}
	root := t.TempDir()
	bin := installerFixture(t, root)
	bindir := filepath.Join(root, "installed")
	for i := range steps {
		if steps[i] != '\n' || i == len(steps)-1 {
			continue
		}
		cut := string(script[:len(script)-len(steps)+i+1])
		cmd := exec.Command(sh)
		cmd.Stdin = strings.NewReader(cut)
		cmd.Env = []string{"PATH=" + bin, "HOME=" + root, "TMPDIR=" + root, "SHELL=/bin/sh",
			"COOP_VERSION=v9.9.9", "COOP_NO_BUILD=1", "COOP_BIN_DIR=" + bindir, "TEST_ROOT=" + root}
		out, err := cmd.CombinedOutput()
		if _, statErr := os.Stat(bindir); err == nil || !os.IsNotExist(statErr) {
			t.Fatalf("install.sh cut after line %d: exit %v, install folder %v\n%s", strings.Count(cut, "\n"), err, statErr, out)
		}
	}
}

// The installer's commands inherit its standard input, which under `curl | sh` is the script. One
// that reads it must not swallow the steps still to run.
func TestInstallSurvivesACommandThatReadsItsInput(t *testing.T) {
	root := t.TempDir()
	bin := installerFixture(t, root)
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Skip("cat not available")
	}
	// The real tar reads no input here; this one drains it first.
	tarPath, err := os.Readlink(filepath.Join(bin, "tar"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(bin, "tar")); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(bin, "tar"), "#!/bin/sh\n"+cat+" >/dev/null\nexec "+tarPath+" \"$@\"\n", 0o755)
	script, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, shell := range []string{"sh", "dash", "bash"} {
		path, err := exec.LookPath(shell)
		if err != nil {
			continue
		}
		cmd := exec.Command(path)
		cmd.Stdin = bytes.NewReader(script)
		cmd.Env = []string{"PATH=" + bin, "HOME=" + root, "TMPDIR=" + root, "SHELL=/bin/sh",
			"COOP_VERSION=v9.9.9", "COOP_NO_BUILD=1", "COOP_BIN_DIR=" + filepath.Join(root, shell), "TEST_ROOT=" + root}
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "Done.") {
			t.Errorf("%s stopped after a command read its input: %v\n%s", shell, err, out)
		}
	}
}

// A redirect cannot move a download to plain HTTP, where anyone on the network could replace it.
func TestInstallRefusesARedirectToPlainHTTP(t *testing.T) {
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("curl not available")
	}
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("plain")) }))
	defer plain.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-http":
			http.Redirect(w, r, plain.URL, http.StatusFound)
		case "/to-https":
			http.Redirect(w, r, "/file", http.StatusFound)
		default:
			_, _ = w.Write([]byte("secure"))
		}
	}))
	defer secure.Close()
	root := t.TempDir()
	ca := filepath.Join(root, "ca.pem")
	writeFixture(t, ca, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: secure.Certificate().Raw})), 0o600)
	fetch := func(url string) (string, error) {
		dest := filepath.Join(root, "download")
		_ = os.Remove(dest)
		cmd := exec.Command("sh", "-c", `. ./install.sh; tmp=$1; fetch "$2" "$3" || { cat "$tmp/fetch.err"; exit 1; }`, "sh", root, url, dest)
		cmd.Env = []string{"PATH=" + filepath.Dir(curl) + ":" + os.Getenv("PATH"), "HOME=" + root, "COOP_INSTALL_LIB=1", "CURL_CA_BUNDLE=" + ca}
		out, err := cmd.CombinedOutput()
		if err != nil {
			return string(out), err
		}
		got, err := os.ReadFile(dest)
		return string(got), err
	}
	if got, err := fetch(secure.URL + "/to-https"); err != nil || got != "secure" {
		t.Fatalf("an HTTPS redirect failed: %v %q", err, got)
	}
	if got, err := fetch(secure.URL + "/to-http"); err == nil || !strings.Contains(got, "http") {
		t.Errorf("a redirect to plain HTTP gave %v %q, want curl to refuse it", err, got)
	}
}

// installStub is the coop binary in the fixture release: it prints its version, and records the
// build and doctor calls with the exit codes the test chose.
const installStub = `#!/bin/sh
case "$1" in
  version) echo fixture ;;
  build)
    printf 'build %s %s\n' "$2" "$3" >> "$TEST_CALLS"
    if test "$TEST_BUILD_EXIT" = 0; then
      printf '✓ Box image built\n  14 supervised editor sessions will reconnect with the new image.\n'
    fi
    exit "$TEST_BUILD_EXIT" ;;
  doctor)
    printf 'doctor\n' >> "$TEST_CALLS"
    printf 'Checking the co:op box on the Docker runtime\n'
    exit "$TEST_DOCTOR_EXIT" ;;
  *) exit 97 ;;
esac
`

// installerFixture puts under root the one release install.sh can download, v9.9.9 for Linux on
// x86-64, and returns a PATH folder with the tools the installer runs. uname and curl are fakes, so
// nothing reaches the network. Any other release download fails as GitHub's does: v5.0.0 with a 500,
// v4.0.0 because the server stalls, and every other version with a 404. The run needs TEST_ROOT=root in its environment.
func installerFixture(t *testing.T, root string) string {
	t.Helper()
	bin := filepath.Join(root, "tools")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tr", "mktemp", "rm", "awk", "cut", "tar", "gzip", "dirname", "mkdir", "install", "mv", "cp", "cat", "grep"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Skipf("%s unavailable: %v", name, err)
		}
		if err := os.Symlink(path, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	sha, err := exec.LookPath("sha256sum")
	if err != nil {
		sha, err = exec.LookPath("shasum")
	}
	if err != nil {
		t.Skip("no SHA-256 utility available")
	}
	if err := os.Symlink(sha, filepath.Join(bin, filepath.Base(sha))); err != nil {
		t.Fatal(err)
	}
	installerRelease(t, root, installStub)
	writeFixture(t, filepath.Join(bin, "uname"), "#!/bin/sh\ncase \"$1\" in -s) echo Linux;; -m) echo x86_64;; *) exit 97;; esac\n", 0o755)
	// It takes only the forms install.sh uses: curl -fsSL <limits> -o <file> <URL>, and
	// wget <limits> -O <file> <URL> where a test renames it. Without the limits, a real one would
	// wait forever on a stalled server, or an hour or more for wget's 20 tries. Like curl, a failed request writes no file; like wget, it leaves an
	// empty one and ends its log with the error and a blank line.
	writeFixture(t, filepath.Join(bin, "curl"), `#!/bin/sh
out= url= limits= tool=${0##*/}
while [ "$#" -gt 0 ]; do
  case "$tool $1" in
    'curl -fsSL' | 'curl --proto' | 'curl =https') ;;
    'curl --connect-timeout' | 'curl --speed-limit' | 'curl --speed-time' | 'wget -T' | 'wget -t')
      limits="$limits $1 $2"; shift ;;
    'curl -o' | 'wget -O') out=$2; shift ;;
    *' https://'*) test -z "$url" || exit 97; url=$1 ;;
    *) exit 97 ;;
  esac
  shift
done
test -n "$out" && test -n "$url" || exit 97
case "$tool$limits" in
  'curl --connect-timeout 30 --speed-limit 1 --speed-time 60' | 'wget -T 60 -t 3') ;;
  *) echo "$tool would wait forever on a stalled server" >&2; exit 97 ;;
esac
release=https://github.com/AndrewDryga/coop/releases/download
case "$url" in
  https://api.github.com/*) code=403 ;;
  https://github.com/AndrewDryga/coop/releases/latest/download/checksums.txt) cp "$TEST_ROOT/checksums" "$out"; code=200 ;;
  "$release"/v9.9.9/coop_9.9.9_linux_amd64.tar.gz) cp "$TEST_ROOT/archive" "$out"; code=200 ;;
  "$release"/v9.9.9/checksums.txt) cp "$TEST_ROOT/checksums" "$out"; code=200 ;;
  "$release"/v9.9.9/checksums.txt.bundle) printf fixture > "$out"; code=200 ;;
  "$release"/v5.0.0/*) code=500 ;;
  "$release"/v4.0.0/*) code=stalled ;;
  "$release"/*) code=404 ;;
  *) exit 97 ;;
esac
test "$code" = 200 && exit 0
if test "$tool" = wget; then
  : > "$out"
  if test "$code" = stalled; then
    printf '%s\n' "HTTP request sent, awaiting response... Read error (Connection timed out) in headers." 'Giving up.' '' >&2
    exit 4
  fi
  printf '%s\n' "--2026-12-28 13:00:00--  $url" "HTTP request sent, awaiting response... $code Nope" \
    "2026-12-28 13:00:00 ERROR $code: Nope." '' >&2
  exit 8
fi
if test "$code" = stalled; then
  echo 'curl: (28) Operation too slow. Less than 1 bytes/sec transferred the last 60 seconds' >&2
  exit 28
fi
echo "curl: (22) The requested URL returned error: $code" >&2
exit 22
`, 0o755)
	return bin
}

// installerRelease makes stub the coop binary in the fixture release under root.
func installerRelease(t *testing.T, root, stub string) {
	t.Helper()
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "coop", Mode: 0o755, Size: int64(len(stub))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(stub)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(root, "archive"), archive.String(), 0o600)
	writeFixture(t, filepath.Join(root, "checksums"), fmt.Sprintf("%[2]s  coop_9.9.9_darwin_amd64.tar.gz\n%[1]x  coop_9.9.9_linux_amd64.tar.gz\n%[2]s  coop_9.9.9_linux_arm64.tar.gz\n",
		sha256.Sum256(archive.Bytes()), strings.Repeat("0", 64)), 0o600)
}

func writeFixture(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

// TestInstallVerifyChecksum exercises install.sh's verify_checksum helper without network: it
// sources the script (COOP_INSTALL_LIB=1 stops it before any download) and checks that a matching
// entry passes while missing metadata/archive bytes, a mismatch, or an unavailable SHA tool all
// fail closed.
func TestInstallVerifyChecksum(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	if _, err := exec.LookPath("sha256sum"); err != nil {
		if _, err := exec.LookPath("shasum"); err != nil {
			t.Skip("no SHA-256 utility (sha256sum or shasum) available")
		}
	}
	dir := t.TempDir()
	archive := filepath.Join(dir, "coop.tar.gz")
	payload := []byte("the release archive bytes")
	if err := os.WriteFile(archive, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	good := hex.EncodeToString(sum[:])

	sums := filepath.Join(dir, "checksums.txt")
	content := good + "  coop_match.tar.gz\n" +
		"0000000000000000000000000000000000000000000000000000000000000000  coop_wrong.tar.gz\n"
	if err := os.WriteFile(sums, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	// Source install.sh for its functions only, then call verify_checksum with our fixture.
	verify := func(asset string) error {
		cmd := exec.Command("sh", "-c", `. ./install.sh; verify_checksum "$1" "$2" "$3"`,
			"sh", asset, sums, archive)
		cmd.Env = append(os.Environ(), "COOP_INSTALL_LIB=1")
		return cmd.Run()
	}

	if err := verify("coop_match.tar.gz"); err != nil {
		t.Errorf("a matching checksum entry should verify, got: %v", err)
	}
	if verify("coop_missing.tar.gz") == nil {
		t.Error("a missing checksum entry must fail closed, not install unverified")
	}
	if verify("coop_wrong.tar.gz") == nil {
		t.Error("a present-but-wrong checksum must abort")
	}
	missingSums := filepath.Join(dir, "missing-checksums.txt")
	cmd := exec.Command("sh", "-c", `. ./install.sh; verify_checksum "$1" "$2" "$3"`,
		"sh", "coop_match.tar.gz", missingSums, archive)
	cmd.Env = append(os.Environ(), "COOP_INSTALL_LIB=1")
	if cmd.Run() == nil {
		t.Error("an unreadable checksum file must fail closed")
	}
	missingArchive := filepath.Join(dir, "missing-coop.tar.gz")
	cmd = exec.Command("sh", "-c", `. ./install.sh; verify_checksum "$1" "$2" "$3"`,
		"sh", "coop_match.tar.gz", sums, missingArchive)
	cmd.Env = append(os.Environ(), "COOP_INSTALL_LIB=1")
	if cmd.Run() == nil {
		t.Error("an unreadable release archive must fail closed")
	}
}

func TestInstallVerifyChecksumRequiresTool(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	awk, err := exec.LookPath("awk")
	if err != nil {
		t.Skip("awk not available")
	}
	dir := t.TempDir()
	if err := os.Symlink(awk, filepath.Join(dir, "awk")); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "coop.tar.gz")
	if err := os.WriteFile(archive, []byte("archive"), 0o644); err != nil {
		t.Fatal(err)
	}
	sums := filepath.Join(dir, "checksums.txt")
	if err := os.WriteFile(sums, []byte(strings.Repeat("0", 64)+"  coop.tar.gz\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sh, "-c", `. ./install.sh; verify_checksum "$1" "$2" "$3"`,
		"sh", "coop.tar.gz", sums, archive)
	cmd.Env = []string{"COOP_INSTALL_LIB=1", "HOME=" + t.TempDir(), "PATH=" + dir}
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("verification without sha256sum or shasum must fail")
	}
	if !strings.Contains(string(out), "No SHA-256 tool found") {
		t.Errorf("missing actionable SHA-tool error: %s", out)
	}
}

// TestInstallAtomicInstall exercises install.sh's atomic_install helper without network
// (COOP_INSTALL_LIB=1 stops the script before any download): it must land the file with
// mode 0755, overwrite an existing destination, and do so by rename — the destination's
// inode changes — proving a self-update can replace the *running* binary without ETXTBSY
// or corruption, and leave no .coop.new.* staging file behind.
func TestInstallAtomicInstall(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.WriteFile(src, []byte("#!/bin/sh\necho v2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	bindir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bindir, 0o755); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(bindir, "coop")
	// Pre-existing destination with different content, to prove overwrite + inode swap.
	if err := os.WriteFile(dest, []byte("old binary v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldIno := inodeOf(t, dest)

	cmd := exec.Command("sh", "-c", `. ./install.sh; atomic_install "$1" "$2"`, "sh", src, dest)
	cmd.Env = append(os.Environ(), "COOP_INSTALL_LIB=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("atomic_install failed: %v\n%s", err, out)
	}

	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "#!/bin/sh\necho v2\n" {
		t.Errorf("destination content = %q, want the new binary", got)
	}
	if fi, err := os.Stat(dest); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm() != 0o755 {
		t.Errorf("destination mode = %v, want 0755", fi.Mode().Perm())
	}
	if newIno := inodeOf(t, dest); newIno == oldIno {
		t.Errorf("destination inode unchanged (%d) — atomic_install must rename, not overwrite in place", newIno)
	}

	entries, err := os.ReadDir(bindir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".coop.new.") {
			t.Errorf("staging file left behind: %s", e.Name())
		}
	}
}

// Power loss or SIGKILL leaves the staged copy beside the installed coop. A later
// install removes one over a day old, and never one that another install may be writing.
func TestInstallRemovesAnOldStagedCopy(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	dir := t.TempDir()
	src, bindir := filepath.Join(dir, "src"), filepath.Join(dir, "bin folder")
	writeFixture(t, src, installStub, 0o755)
	if err := os.Mkdir(bindir, 0o755); err != nil {
		t.Fatal(err)
	}
	stay := map[string]time.Duration{".coop.new.2": time.Hour, ".coop.new.3": 23 * time.Hour, ".coop.newer": 96 * time.Hour, "other": 96 * time.Hour}
	for name, age := range stay {
		writeAged(t, filepath.Join(bindir, name), age)
	}
	writeAged(t, filepath.Join(bindir, ".coop.new.1"), 96*time.Hour)
	cmd := exec.Command("sh", "-euc", `. ./install.sh; atomic_install "$1" "$2"`, "sh", src, filepath.Join(bindir, "coop"))
	cmd.Env = append(os.Environ(), "COOP_INSTALL_LIB=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("atomic_install failed: %v\n%s", err, out)
	}
	if _, err := os.Lstat(filepath.Join(bindir, ".coop.new.1")); !os.IsNotExist(err) {
		t.Errorf("the old staged copy stayed: %v", err)
	}
	for _, name := range append(slices.Collect(maps.Keys(stay)), "coop") {
		if _, err := os.Lstat(filepath.Join(bindir, name)); err != nil {
			t.Errorf("%s was removed: %v", name, err)
		}
	}
}

func writeAged(t *testing.T, path string, age time.Duration) {
	t.Helper()
	writeFixture(t, path, "partial", 0o755)
	when := time.Now().Add(-age)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
}

func inodeOf(t *testing.T, path string) uint64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Skip("no syscall.Stat_t on this platform")
	}
	return uint64(st.Ino)
}

// TestInstallBundleRequired pins the installer's Sigstore policy: every release from v2.2.2 on
// ships checksums.txt.bundle, so with cosign present a missing bundle aborts the install instead
// of downgrading to a warning; older tags, which were never signed, still install on the checksum
// alone; a tag that is not a plain version fails closed.
func TestInstallBundleRequired(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	required := func(tag string) bool {
		cmd := exec.Command("sh", "-c", `. ./install.sh; bundle_required "$1"`, "sh", tag)
		cmd.Env = append(os.Environ(), "COOP_INSTALL_LIB=1")
		return cmd.Run() == nil
	}
	for tag, want := range map[string]bool{
		"v2.2.2": true, "v2.2.10": true, "v2.10.0": true, "v9.1.0": true, "v10.0.0": true,
		"v2.2.1": false, "v1.9.9": false, "v0.1.0": false,
		"latest": true, "": true, "v2.2.2-rc1": true,
	} {
		if got := required(tag); got != want {
			t.Errorf("bundle_required(%q) = %v, want %v", tag, got, want)
		}
	}
}

// The Zsh guidance has to WORK, not merely read well: the first fpath entry on a clean macOS Zsh
// is /usr/local/share/zsh/site-functions, absent and unwritable, so a sequence aimed there fails
// at the redirect. This runs the printed sequence in a
// disposable HOME with `zsh -f`, and checks the one thing sourcing is for: the nocorrect alias,
// which autoloading alone would never define.
func TestInstallZshGuidanceActuallyWorks(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is not installed")
	}
	binary := filepath.Join(t.TempDir(), "coop")
	if out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build coop: %v\n%s", err, out)
	}
	home := t.TempDir()
	script := "set -e\n" +
		"mkdir -p ~/.config/coop\n" +
		binary + " completion zsh > ~/.config/coop/completion.zsh\n" +
		"autoload -Uz compinit; compinit -u 2>/dev/null\n" +
		"source ~/.config/coop/completion.zsh\n" +
		"alias coop\n"
	cmd := exec.Command(zsh, "-f", "-c", script)
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the printed Zsh instructions failed on a clean shell: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "nocorrect coop") {
		t.Errorf("sourcing the integration did not define the nocorrect alias:\n%s", out)
	}
}
