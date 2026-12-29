package box

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// Only a hidden path Git tracks is listed: an untracked hidden file is no Git problem, and a hidden
// folder stands for the tracked files inside it.
func TestTrackedHiddenPathsListsOnlyWhatGitTracks(t *testing.T) {
	repo, git := gitrepo.New(t)
	for _, rel := range []string{".npmrc", ".env", "plain.txt", "secrets/a.pem", "secrets/deep/b.pem", "empty-secrets/c.pem", "odd name's.env", "sec"} {
		writeRepoFile(t, filepath.Join(repo, rel), "x\n")
	}
	git("add", "--", ".npmrc", "plain.txt", "secrets", "odd name's.env", "sec")
	git("commit", "-qm", "fixture")
	before, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}

	// "se" and "secret" are hidden names that only start a tracked path's name; ".env" and
	// "empty-secrets" are hidden and untracked; "secrets/a.pem" sits under the hidden "secrets".
	hidden := []string{".env", ".npmrc", "empty-secrets", "odd name's.env", "se", "secret", "secrets", "secrets/a.pem"}
	got, err := trackedHiddenPaths(repo, hidden)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{".npmrc", "odd name's.env", "secrets"}; !slices.Equal(got, want) {
		t.Errorf("tracked hidden paths = %q, want %q", got, want)
	}
	if after, err := os.ReadFile(filepath.Join(repo, ".git", "index")); err != nil || string(after) != string(before) {
		t.Errorf("listing changed the index (read error: %v)", err)
	}

	// A hidden file inside a folder that is not hidden is found by its full path.
	if got, err := trackedHiddenPaths(repo, []string{"secrets/deep/b.pem"}); err != nil || !slices.Equal(got, []string{"secrets/deep/b.pem"}) {
		t.Errorf("a nested hidden file = %q, %v; want it listed", got, err)
	}
	if got, err := trackedHiddenPaths(repo, nil); err != nil || got != nil {
		t.Errorf("nothing hidden = %q, %v; want nothing", got, err)
	}
	if got, err := trackedHiddenPaths(repo, []string{".env", "absent.key"}); err != nil || len(got) != 0 {
		t.Errorf("only untracked hidden paths = %q, %v; want nothing", got, err)
	}
}

func TestTrackedHiddenPathsOutsideAndInABrokenRepository(t *testing.T) {
	plain := t.TempDir()
	writeRepoFile(t, filepath.Join(plain, ".npmrc"), "x\n")
	if got, err := trackedHiddenPaths(plain, []string{".npmrc"}); err != nil || got != nil {
		t.Errorf("a folder without Git = %q, %v; want nothing", got, err)
	}

	// Git refuses this folder. That is an error to report, never an empty list.
	writeRepoFile(t, filepath.Join(plain, ".git"), "not a repository\n")
	if got, err := trackedHiddenPaths(plain, []string{".npmrc"}); err == nil {
		t.Errorf("a repository Git cannot read = %q, want an error", got)
	}
}

// TracksHiddenPath judges every tracked path by the rules a launch hides by: a secret name, a
// .coopignore rule that hides a folder, and a hidden file that only the commit onto has.
func TestTracksHiddenPathJudgesTheIndexAndTheCommitOnto(t *testing.T) {
	repo, git := gitrepo.New(t)
	writeRepoFile(t, filepath.Join(repo, "plain.txt"), "x\n")
	git("add", "plain.txt")
	git("commit", "-qm", "plain")
	plain := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if hides, err := TracksHiddenPath(repo, plain); err != nil || hides {
		t.Fatalf("a repository with no hidden path = %v, %v; want false", hides, err)
	}
	// Only the commit onto tracks .npmrc; the index does not.
	writeRepoFile(t, filepath.Join(repo, ".npmrc"), "token\n")
	git("add", ".npmrc")
	git("commit", "-qm", "npmrc")
	onto := forkspace.GitOut(repo, "rev-parse", "HEAD")
	git("reset", "-q", "--hard", plain)
	if hides, err := TracksHiddenPath(repo, ""); err != nil || hides {
		t.Fatalf("the index alone = %v, %v; want false", hides, err)
	}
	if hides, err := TracksHiddenPath(repo, onto); err != nil || !hides {
		t.Fatalf("a hidden file in the commit onto = %v, %v; want true", hides, err)
	}
	// A folder .coopignore hides hides the tracked file inside it.
	writeRepoFile(t, filepath.Join(repo, "private", "notes.txt"), "x\n")
	writeRepoFile(t, filepath.Join(repo, ".coopignore"), "private/\n")
	git("add", "private")
	git("commit", "-qm", "private")
	if hides, err := TracksHiddenPath(repo, ""); err != nil || !hides {
		t.Fatalf("a tracked file in a hidden folder = %v, %v; want true", hides, err)
	}
}

func TestHiddenPathsComeFromTheRepositoryOnly(t *testing.T) {
	entries := []fsfilter.Entry{{Path: ".npmrc", Flags: fsfilter.Secret}, {Path: "locked.txt", Flags: fsfilter.ReadOnly}}
	other := []fsfilter.Entry{{Path: "other.env", Flags: fsfilter.Secret}}
	admission := &filesystemAdmission{snapshots: []*filesystemSnapshot{
		{root: "/repo", policy: fsfilter.Policy{Entries: entries}},
		{root: "/companion", policy: fsfilter.Policy{Entries: other}},
	}}
	if got := admission.hiddenPaths("/repo"); !slices.Equal(got, []string{".npmrc"}) {
		t.Errorf("hidden paths = %q, want only the repository's secret", got)
	}

	mounts := []Mount{
		{Kind: Bind, Source: "/repo", Target: "/work"},
		{Kind: Decoy, Target: "/work/.npmrc"},
		{Kind: DirDecoy, Target: "/work/secrets"},
		{Kind: Policy, Source: "/repo/.coopignore", Target: "/work/.coopignore"},
		{Kind: Decoy, Target: "/workspace/.env"},
	}
	if got := mountHiddenPaths(mounts, "/work"); !slices.Equal(got, []string{".npmrc", "secrets"}) {
		t.Errorf("mount hidden paths = %q, want the two decoys under the workdir", got)
	}
}

func TestHiddenTrackedNoteText(t *testing.T) {
	if got := hiddenTrackedNote(nil, false, nil); got != "" {
		t.Errorf("a box that hides no tracked path gets a note:\n%s", got)
	}

	want := `
# Hidden tracked files (coop secret protection)
Git tracks these paths and this box hides them:
  .npmrc
"git status" shows each one as modified, and a Git command that reads one stops with
"Permission denied" and "cannot hash", exit 128. Neither is an edit of yours.
"git diff --quiet" and "git diff --exit-code" exit 0 for no difference and 1 for a difference.
Any other exit status is a failed check: it shows neither a clean tree nor a change.
These commands leave the named paths out, from any folder of the repository:
  git status --short -- ':(top)' ':(top,exclude,literal).npmrc'
  git diff --quiet -- ':(top)' ':(top,exclude,literal).npmrc'
  git diff --quiet HEAD -- ':(top)' ':(top,exclude,literal).npmrc'
Their result covers every path but those, and says nothing about those.
"git diff --cached --quiet" compares the index with HEAD and reads no file, so it works for every
path, hidden ones included.
"git rebase" refuses to start while a hidden path shows as modified ("You have unstaged changes").
Do not work around that: say in your report that the rebase needs a host session.
In your report, list the hidden paths as not checked in this box.
`
	if got := hiddenTrackedNote([]string{".npmrc"}, false, nil); got != want {
		t.Errorf("note =\n%s\nwant\n%s", got, want)
	}

	mount := hiddenTrackedNote([]string{".npmrc"}, true, nil)
	if !strings.Contains(mount, "Each one is an empty read-only file or folder in this box") || strings.Contains(mount, "Permission denied") {
		t.Errorf("the mount-protection note describes the wrong backend:\n%s", mount)
	}
	if !strings.Contains(mount, "':(top,exclude,literal).npmrc'") || !strings.Contains(mount, "Any other exit status is a failed check") {
		t.Errorf("the mount-protection note lacks the commands or the exit rule:\n%s", mount)
	}

	failed := hiddenTrackedNote([]string{".npmrc"}, false, errors.New("git ls-files: exit status 128"))
	if !strings.Contains(failed, "co:op could not list the tracked paths that this box hides") ||
		!strings.Contains(failed, "Any other exit status is a failed check") || strings.Contains(failed, ".npmrc") {
		t.Errorf("a failed listing must say so and name no path:\n%s", failed)
	}
}

// A name goes into a shell command only when it can be read on one line as it is. The rest are
// counted, and the note says no command leaves them out.
func TestHiddenTrackedNoteQuotesAndBoundsNames(t *testing.T) {
	note := hiddenTrackedNote([]string{"a b's.env", "line\nbreak.env", "zero\u200bwidth.env", "bad\xffutf.env", strings.Repeat("n", maxHiddenTrackedPathBytes+1)}, false, nil)
	if want := `':(top,exclude,literal)a b'\''s.env'`; !strings.Contains(note, want) {
		t.Errorf("note lacks the quoted pathspec %s:\n%s", want, note)
	}
	for _, unsafe := range []string{"break.env", "zero", "utf.env", "nnnn"} {
		if strings.Contains(note, unsafe) {
			t.Errorf("note carries the unsafe name part %q:\n%s", unsafe, note)
		}
	}
	if !strings.Contains(note, "  and 4 more, not named here\n") || !strings.Contains(note, "No command here leaves out the paths that are not named") {
		t.Errorf("note does not count the unnamed paths:\n%s", note)
	}
	if exact := hiddenTrackedNote([]string{strings.Repeat("n", maxHiddenTrackedPathBytes)}, false, nil); strings.Contains(exact, "more, not named") {
		t.Errorf("a name of exactly the length limit is not named:\n%s", exact)
	}

	var many []string
	for i := range maxHiddenTrackedNamed + 3 {
		many = append(many, "k"+string(rune('a'+i))+".pem")
	}
	capped := hiddenTrackedNote(many, false, nil)
	if got := strings.Count(capped, "\n  k"); got != maxHiddenTrackedNamed {
		t.Errorf("note names %d paths, want %d", got, maxHiddenTrackedNamed)
	}
	if !strings.Contains(capped, "  and 3 more, not named here\n") {
		t.Errorf("note does not say how many more:\n%s", capped)
	}

	only := hiddenTrackedNote([]string{"line\nbreak.env"}, false, nil)
	if strings.Contains(only, "These commands") || !strings.Contains(only, "  and 1 more, not named here\n") {
		t.Errorf("with no name to exclude the note must offer no exclusion command:\n%s", only)
	}
}

// The note's commands run against real Git and a tracked file Git cannot read, which is what a box
// with eBPF protection has: the plain check fails with 128, and the note's own commands still
// tell a clean tree from an edit and from staged work.
func TestHiddenTrackedNoteCommandsWorkBesideAnUnreadableTrackedFile(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads a file with no permission bits")
	}
	repo, git := gitrepo.New(t)
	writeRepoFile(t, filepath.Join(repo, ".npmrc"), "registry=https://registry.npmjs.org/\n")
	writeRepoFile(t, filepath.Join(repo, "it's here.key"), "x\n")
	writeRepoFile(t, filepath.Join(repo, "docs/guide.md"), "guide\n")
	git("add", ".")
	git("commit", "-qm", "fixture")
	hidden := []string{".npmrc", "it's here.key"}
	later := time.Now().Add(time.Hour)
	for _, name := range hidden {
		file := filepath.Join(repo, name)
		// A changed time makes Git read the file again, as the box's different inode numbers do.
		if err := os.Chtimes(file, later, later); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(file, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(file, 0o600) })
	}
	tracked, err := trackedHiddenPaths(repo, hidden)
	if err != nil {
		t.Fatal(err)
	}
	note := hiddenTrackedNote(tracked, false, nil)
	var status, unstaged, full string
	for _, line := range strings.Split(note, "\n") {
		switch line = strings.TrimSpace(line); {
		case strings.HasPrefix(line, "git status --short -- "):
			status = line
		case strings.HasPrefix(line, "git diff --quiet -- "):
			unstaged = line
		case strings.HasPrefix(line, "git diff --quiet HEAD -- "):
			full = line
		}
	}
	if status == "" || unstaged == "" || full == "" {
		t.Fatalf("the note lacks a command:\n%s", note)
	}
	env := append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+filepath.Join(t.TempDir(), "noglobal"),
		"GIT_CONFIG_SYSTEM="+filepath.Join(t.TempDir(), "nosystem"))
	// Every command runs in a subfolder: the note promises they work from any folder.
	expect := func(command string, want int) string {
		t.Helper()
		cmd := exec.Command("sh", "-c", command)
		cmd.Dir, cmd.Env = filepath.Join(repo, "docs"), env
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Fatalf("%s: %v", command, err)
		}
		if code := cmd.ProcessState.ExitCode(); code != want {
			t.Fatalf("%s: exit %d, want %d\n%s", command, code, want, out)
		}
		return string(out)
	}

	// Git's --quiet reports the unreadable file as a difference in some versions and stops with 128 in
	// others (the box's); without --quiet every version stops.
	if out := expect("git diff --exit-code HEAD", 128); !strings.Contains(out, "cannot hash") {
		t.Errorf("the plain check failed without the hash error:\n%s", out)
	}
	quiet := exec.Command("sh", "-c", "git diff --quiet HEAD")
	quiet.Dir, quiet.Env = repo, env
	if err := quiet.Run(); err == nil {
		t.Error("git diff --quiet HEAD passed beside an unreadable tracked file")
	}
	if out := expect("git status --short", 0); !strings.Contains(out, ".npmrc") {
		t.Errorf("plain status does not show the unreadable file:\n%s", out)
	}
	if out := expect(status, 0); out != "" {
		t.Errorf("clean tree: %s printed\n%s", status, out)
	}
	expect(unstaged, 0)
	expect(full, 0)
	expect("git diff --cached --quiet", 0)

	writeRepoFile(t, filepath.Join(repo, "docs/guide.md"), "guide, edited\n")
	if out := expect(status, 0); !strings.Contains(out, "guide.md") || strings.Contains(out, ".npmrc") {
		t.Errorf("after an edit: %s printed\n%s", status, out)
	}
	expect(unstaged, 1)
	expect(full, 1)
	expect("git diff --cached --quiet", 0)

	git("add", "--", "docs/guide.md")
	expect(unstaged, 0)
	expect(full, 1)
	expect("git diff --cached --quiet", 1)
}

// A launch puts the note in the instructions it mounts, for an ordinary agent and for a consult
// lead, whose file is written apart from the others. The runtime here is not Docker, so the box
// gets mount protection.
func TestRunTellsAgentsWhichTrackedPathsTheBoxHides(t *testing.T) {
	pinHome(t)
	for name, lead := range map[string]string{"agent": "", "consult lead": "claude"} {
		t.Run(name, func(t *testing.T) {
			repo, git := gitrepo.New(t)
			for _, rel := range []string{".npmrc", ".env", "plain.txt"} {
				writeRepoFile(t, filepath.Join(repo, rel), "x\n")
			}
			git("add", "--", ".npmrc", "plain.txt")
			git("commit", "-qm", "fixture")
			capture := filepath.Join(t.TempDir(), "instructions")
			shim := filepath.Join(t.TempDir(), "rt")
			script := "#!/bin/sh\nfor a in \"$@\"; do case \"$a\" in *:/home/node/.claude/CLAUDE.md:ro) cat \"${a%%:/home/node/*}\" >> " +
				strconv.Quote(capture) + " ;; esac; done\n"
			if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "open"}
			if code, err := Run(cfg, runtime.Runtime{Name: shim}, RunSpec{
				Image: "i", Repo: repo, Cmd: []string{"true"}, Batch: true, Quiet: true,
				Agent: "claude", Homes: true, ConsultLead: lead,
			}); code != 0 || err != nil {
				t.Fatalf("Run = (%d, %v), want success", code, err)
			}
			got, err := os.ReadFile(capture)
			if err != nil {
				t.Fatalf("the instruction file was not mounted: %v", err)
			}
			// The lead's file ends without the note's last line break.
			if want := strings.TrimSuffix(hiddenTrackedNote([]string{".npmrc"}, true, nil), "\n"); !strings.Contains(string(got), want) {
				t.Fatalf("the instructions lack the note for the tracked .npmrc:\n%s", got)
			}
		})
	}
}

func TestHiddenTrackedEnvNamesEveryPathOrNone(t *testing.T) {
	if got := hiddenTrackedEnv([]string{".npmrc", "config/[local].env"}, nil); got != "COOP_HIDDEN_TRACKED=.npmrc\nconfig/[local].env" {
		t.Fatalf("env = %q, want both paths, one on a line", got)
	}
	for name, got := range map[string]string{
		"no hidden tracked path":    hiddenTrackedEnv(nil, nil),
		"a list Git could not give": hiddenTrackedEnv([]string{".npmrc"}, errors.New("git failed")),
		"a path with a line break":  hiddenTrackedEnv([]string{".npmrc", "odd\nname"}, nil),
	} {
		if got != "" {
			t.Errorf("%s: env = %q, want none", name, got)
		}
	}
}

// docs/secrets.md: a name decides, not Git, until a person approves the file's exact content. A
// tracked public certificate under a built-in name is hidden from the box and from the project's image
// build. An approval shows that content in both, and other content is hidden again. The bundle name
// beside it was never hidden, and the private key next to it stays hidden throughout.
func TestATrackedPublicCertificateIsHiddenByItsName(t *testing.T) {
	pinHome(t)
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	repo, git := gitrepo.New(t)
	const list, bundle, key = "marker/trust/C2PA-TRUST-LIST.pem", "marker/trust/ca-bundle.pem", "marker/trust/signing.pem"
	for _, rel := range []string{list, bundle} {
		writeRepoFile(t, filepath.Join(repo, rel), "-----BEGIN CERTIFICATE-----\n")
	}
	writeRepoFile(t, filepath.Join(repo, key), "-----BEGIN PRIVATE KEY-----\n")
	writeRepoFile(t, filepath.Join(repo, ".dockerignore"), "!"+list+"\n")
	git("add", "--", ".")
	git("commit", "-qm", "fixture")

	check := func(state string, want map[string]bool) {
		t.Helper()
		entries, err := buildContextSelection(t.Context(), repo)
		if err != nil {
			t.Fatal(err)
		}
		// The long name has more letter-case spellings than one cover list holds.
		mounts, _, err := launchMounts(&config.Config{AllowCaseExposedSecrets: true}, repo, "/work")
		if err != nil {
			t.Fatal(err)
		}
		hidden := mountHiddenPaths(mounts, "/work")
		for rel, visible := range want {
			if got := !slices.Contains(hidden, rel); got != visible {
				t.Errorf("%s: %s visible in the box = %v, want %v", state, rel, got, visible)
			}
			if got := slices.ContainsFunc(entries, func(entry contextEntry) bool { return filepath.ToSlash(entry.rel) == rel }); got != visible {
				t.Errorf("%s: %s in the image build = %v, want %v", state, rel, got, visible)
			}
		}
	}
	approve := func() {
		t.Helper()
		if err := ApproveTrackedFile(t.Context(), repo, list, "", func(HiddenFile) bool { return true }); err != nil {
			t.Fatal(err)
		}
	}
	check("before an approval", map[string]bool{list: false, bundle: true, key: false})
	if err := checkIgnoredShare(repo, list); err == nil {
		t.Error("the exception for Git-ignored files takes a tracked secret name")
	}
	approve()
	check("approved", map[string]bool{list: true, bundle: true, key: false})
	writeRepoFile(t, filepath.Join(repo, list), "-----BEGIN CERTIFICATE-----\nanother\n")
	check("changed", map[string]bool{list: false, bundle: true, key: false})
	approve()
	check("approved again", map[string]bool{list: true, bundle: true, key: false})
	if err := WithdrawTrackedFile(t.Context(), repo, list, "", func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	check("withdrawn", map[string]bool{list: false, bundle: true, key: false})
}
