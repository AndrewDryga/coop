package forkctl

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A marker whose private anchor no longer matches it leaves Coop unable to tell which approvals are
// the fork's. Removal keeps the fork, the retry handle, unless the operator forces it.
func TestDestroyForkKeepsAForkWhoseApprovalsCannotBeRetired(t *testing.T) {
	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "held")
	if err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(os.Getenv(box.ServiceStateRootEnv), "service-approvals")
	if err := os.MkdirAll(private, 0o700); err != nil {
		t.Fatal(err)
	}
	anchor := strings.Repeat("a", 32)
	body := []byte("coop-service-approval-v1\n" + anchor + "\n")
	marker := ".coop-service-approval"
	for _, path := range []string{filepath.Join(ws, marker), filepath.Join(private, "service-"+anchor+".anchor")} {
		if err := os.WriteFile(path, body, 0o600); err != nil { // two files, not the one hard link
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(path) })
	}
	if err := forkspace.ExcludeIfRepository(ws, "/"+marker); err != nil {
		t.Fatal(err)
	}

	err = DestroyFork(runtime.Runtime{}, repo, "held", pinnedWorkspace(t, repo, "held"), false)
	if err == nil || !strings.Contains(err.Error(), "fork held was kept: co:op could not retire its approvals") || !pathExists(ws) {
		t.Fatalf("DestroyFork = %v, workspace kept %v; want the fork kept for a retry", err, pathExists(ws))
	}
	if err := DestroyFork(runtime.Runtime{}, repo, "held", pinnedWorkspace(t, repo, "held"), true); err != nil || pathExists(ws) {
		t.Fatalf("forced DestroyFork = %v, workspace left %v; want it removed anyway", err, pathExists(ws))
	}
}

func TestForkAgentMemory(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".git", "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := forkspace.Exclude(ws, ".coop/"); err != nil { // forkspace.Setup establishes this before the first provider run
		t.Fatal(err)
	}
	// A fork with no memory yet.
	if got := ReadForkAgent(ws); got != "" {
		t.Errorf("ReadForkAgent(fresh) = %q, want empty", got)
	}
	// Persist, read back, and confirm it's git-excluded so it never lands.
	if err := SaveForkAgent(ws, "codex"); err != nil {
		t.Fatal(err)
	}
	if got := ReadForkAgent(ws); got != "codex" {
		t.Errorf("ReadForkAgent after save = %q, want codex", got)
	}
	excl, _ := os.ReadFile(filepath.Join(ws, ".git", "info", "exclude"))
	if !strings.Contains(string(excl), ".coop/") {
		t.Errorf(".git/info/exclude missing .coop/: %q", excl)
	}
	// An explicit switch updates the memory; the exclude isn't duplicated.
	if err := SaveForkAgent(ws, "antigravity"); err != nil {
		t.Fatal(err)
	}
	if got := ReadForkAgent(ws); got != "antigravity" {
		t.Errorf("ReadForkAgent after switch = %q, want antigravity", got)
	}
	excl2, _ := os.ReadFile(filepath.Join(ws, ".git", "info", "exclude"))
	if strings.Count(string(excl2), ".coop/") != 1 {
		t.Errorf("exclude duplicated .coop/: %q", excl2)
	}
	// A garbage value is ignored (not a known agent).
	if err := os.WriteFile(forkAgentFile(ws), []byte("bogus\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := ReadForkAgent(ws); got != "" {
		t.Errorf("ReadForkAgent(bogus) = %q, want empty", got)
	}
}

// A fork runs, when a launch names no target, the whole target it was made with or last switched to:
// its model, effort and account, not just its agent. A note that names another agent is a leftover
// from before a switch, and never decides which model or account the new agent runs.
func TestForkTargetMemory(t *testing.T) {
	ws := t.TempDir()
	if got := ReadForkTarget(ws); got != "" {
		t.Errorf("ReadForkTarget(no agent) = %q, want none", got)
	}
	if err := SaveForkAgent(ws, "claude"); err != nil {
		t.Fatal(err)
	}
	if got := ReadForkTarget(ws); got != "claude" {
		t.Errorf("ReadForkTarget(agent only) = %q, want the agent alone", got)
	}
	for _, target := range []string{"claude:haiku@personal", "claude/high@work", "claude:haiku/low@personal", "claude"} {
		if err := SaveForkTarget(ws, target); err != nil {
			t.Fatal(err)
		}
		if got := ReadForkTarget(ws); got != target {
			t.Errorf("ReadForkTarget after saving %q = %q", target, got)
		}
	}
	// Switch to another agent: the agent note is rewritten first, so a target left from the old agent
	// is ignored until the launch saves the new one.
	if err := SaveForkTarget(ws, "claude:haiku@personal"); err != nil {
		t.Fatal(err)
	}
	if err := SaveForkAgent(ws, "codex"); err != nil {
		t.Fatal(err)
	}
	if got := ReadForkTarget(ws); got != "codex" {
		t.Errorf("ReadForkTarget after a switch that saved no target = %q, want codex alone, never claude's model", got)
	}
	if err := SaveForkTarget(ws, "codex:gpt-6-luna@personal"); err != nil {
		t.Fatal(err)
	}
	if got := ReadForkTarget(ws); got != "codex:gpt-6-luna@personal" {
		t.Errorf("ReadForkTarget after the switch saved its target = %q", got)
	}
	// The note is a hint in a folder the agent can write: one that is empty or past the limit is
	// ignored, so the agent alone runs.
	for _, note := range []string{"", strings.Repeat("codex@x", forkMetadataFileLimit)} {
		if err := os.WriteFile(forkTargetFile(ws), []byte(note), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := ReadForkTarget(ws); got != "codex" {
			t.Errorf("ReadForkTarget(%d-byte note) = %q, want codex", len(note), got)
		}
	}
}

func TestForkMetadataRefusesSymlinks(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	sentinel := filepath.Join(outside, "sentinel")
	want := "11111111-2222-4333-8444-555555555555\n"
	if err := os.WriteFile(sentinel, []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}

	meta := filepath.Join(ws, ".coop")
	if err := os.Symlink(outside, meta); err != nil {
		t.Fatal(err)
	}
	if err := SaveForkAgent(ws, "claude"); err == nil || !strings.Contains(err.Error(), meta) {
		t.Fatalf("SaveForkAgent through symlink = %v, want path-specific error", err)
	}
	if err := ClearForkSession(ws, "claude", "work"); err == nil || !strings.Contains(err.Error(), meta) {
		t.Fatalf("ClearForkSession through symlink = %v, want path-specific error", err)
	}
	if pathExists(filepath.Join(outside, "agent")) {
		t.Fatal("fork metadata write followed a symlinked .coop directory")
	}
	if err := os.Remove(meta); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(meta, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{forkAgentFile(ws), ForkSessionFile(ws, "claude", "work")} {
		if err := os.Symlink(sentinel, path); err != nil {
			t.Fatal(err)
		}
	}
	if got := ReadForkAgent(ws); got != "" {
		t.Fatalf("ReadForkAgent followed a symlink: %q", got)
	}
	if got := ReadForkSession(ws, "claude", "work"); got != "" {
		t.Fatalf("ReadForkSession followed a symlink: %q", got)
	}
	if err := SaveForkAgent(ws, "antigravity"); err != nil {
		t.Fatal(err)
	}
	if err := SaveForkSession(ws, "claude", "work", strings.TrimSpace(want)); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(sentinel)
	if err != nil || string(data) != want {
		t.Fatalf("fork metadata write changed symlink target: %q, %v", data, err)
	}
	if got := ReadForkAgent(ws); got != "antigravity" {
		t.Fatalf("safe agent replacement = %q, want antigravity", got)
	}
	if got := ReadForkSession(ws, "claude", "work"); got != strings.TrimSpace(want) {
		t.Fatalf("safe session replacement = %q", got)
	}
	if err := ClearForkSession(ws, "claude", "work"); err != nil {
		t.Fatal(err)
	}
	if got := ReadForkSession(ws, "claude", "work"); got != "" {
		t.Fatalf("session after clear = %q, want empty", got)
	}
	if err := ClearForkSession(ws, "claude", "work"); err != nil {
		t.Fatalf("clear missing session: %v", err)
	}
}

func TestForkMetadataReportsNonReplaceableEntry(t *testing.T) {
	ws := t.TempDir()
	path := ForkSessionFile(ws, "claude", "work")
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := SaveForkSession(ws, "claude", "work", "11111111-2222-4333-8444-555555555555"); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("SaveForkSession with directory target = %v, want path-specific error", err)
	}
}

func TestForkRmSafe(t *testing.T) {
	tests := []struct {
		unmerged, dirty, force bool
		wantErr                bool
	}{
		{false, false, false, false}, // clean & merged → ok
		{true, false, false, true},   // unmerged → blocked
		{false, true, false, true},   // dirty → blocked
		{true, true, true, false},    // force overrides everything
	}
	for _, tc := range tests {
		err := ForkRmSafe(tc.unmerged, tc.dirty, tc.force)
		if (err != nil) != tc.wantErr {
			t.Errorf("ForkRmSafe(unmerged=%v dirty=%v force=%v) err = %v, wantErr %v",
				tc.unmerged, tc.dirty, tc.force, err, tc.wantErr)
		}
	}
}

func TestForkRmUnknownDoesNotPromptForOrphanCleanup(t *testing.T) {
	repo := t.TempDir()
	control := &Control{cfg: &config.Config{RepoOverride: repo}}
	code, err := control.ForkRm([]string{"missing"})
	if code != 2 || err == nil || !strings.Contains(err.Error(), `No fork named "missing"`) || strings.Contains(err.Error(), "--yes") {
		t.Fatalf("unknown fork rm = (%d, %v), want immediate no-such-fork", code, err)
	}
}

func TestForkRmDoesNotRetireMissingWorkspaceWithAnotherGenerationReserved(t *testing.T) {
	repo := initRepo(t)
	if _, err := forkspace.Setup(repo, "missing-owned"); err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(repo, "missing-owned")
	if err != nil {
		t.Fatal(err)
	}
	current, err := forkspace.EnsureGenerationLocked(repo, "missing-owned")
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := forkspace.Destroy(repo, "missing-owned", pinnedWorkspace(t, repo, "missing-owned")); err != nil {
		t.Fatal(err)
	}
	older := forkspace.Identity{Name: "missing-owned", Generation: forkspace.Generation(strings.Repeat("a", 32))}
	reservation := forkspace.WorkspaceReservation{
		Version: forkspace.WorkspaceReservationVersion, Fork: older,
		Kind: forkspace.WorkspaceReservationRemoteSession, OwnerStoreID: "store_test",
		OwnerID: "remote_other", CreatedAt: time.Now().UTC(),
	}
	body, err := json.Marshal(reservation)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(forkspace.StateDir(repo), "reservations")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, older.Name+"."+string(older.Generation)+".json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	control := &Control{cfg: &config.Config{RepoOverride: repo}}
	if code, err := control.ForkRm([]string{"missing-owned", "--force", "--yes"}); code != 1 || err == nil ||
		!strings.Contains(err.Error(), "remote-session") {
		t.Fatalf("forced orphan cleanup ignored another generation's owner: (%d, %v)", code, err)
	}
	if after, present, err := forkspace.ReadGeneration(repo, current.Name); err != nil || !present || after != current {
		t.Fatalf("reserved fork name lost its current generation: %+v present=%t err=%v", after, present, err)
	}
}

// TestForkRmRefusesRunning: `coop fork rm` must refuse a fork whose loop is running (its worktree
// is bind-mounted RW into a live container) and must NOT delete the worktree — like merge/prune do.
func TestForkRmRefusesRunning(t *testing.T) {
	repo := t.TempDir()
	a := &Control{cfg: &config.Config{RepoOverride: repo}}
	ws := forkspace.Workspace(repo, "busy")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(forkspace.StateDir(repo), 0o755); err != nil {
		t.Fatal(err)
	}
	// Mark it running by claiming the pidfile for THIS (live) process.
	if err := forkspace.WritePid(repo, "busy", os.Getpid(), testWorkerGeneration); err != nil {
		t.Fatal(err)
	}
	code, err := a.ForkRm([]string{"busy"})
	if code != 1 || err == nil || !strings.Contains(err.Error(), "running or awaiting cleanup") {
		t.Errorf("fork rm of a running fork = (%d, %v), want (1, running or awaiting cleanup)", code, err)
	}
	if !pathExists(ws) {
		t.Error("fork rm refused but still deleted the running fork's worktree")
	}
}

func TestForkRmPreflightsMalformedStateBeforeConfirmation(t *testing.T) {
	repo := initRepo(t)
	a := &Control{cfg: &config.Config{RepoOverride: repo}}
	ws, err := forkspace.Setup(repo, "old")
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte("reap-pending\n2147483646\nWed Jun 18 10:00:00 2026\n")
	path := forkspace.PidPath(repo, "old")
	if err := os.MkdirAll(forkspace.StateDir(repo), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	code, err := a.ForkRm([]string{"old", "--force"}) // no --yes: format refusal must win
	if code != 1 || err == nil || !strings.Contains(err.Error(), "malformed") || !strings.Contains(err.Error(), "then run: coop fork stop old") || strings.Contains(err.Error(), "--yes") {
		t.Fatalf("ForkRm malformed state = (%d, %v), want pre-confirmation format refusal with its recovery", code, err)
	}
	if !pathExists(ws) {
		t.Fatal("unsupported state allowed fork removal")
	}
	if got, readErr := os.ReadFile(path); readErr != nil || string(got) != string(raw) {
		t.Fatalf("unsupported state changed = %q, %v; want exact %q", got, readErr, raw)
	}
}

func TestOneForkName(t *testing.T) {
	const usage = "coop fork rm <name> [<options>]"
	if n, err := oneForkName("rm", usage, []string{"x"}); n != "x" || err != nil {
		t.Errorf("oneForkName(1) = (%q, %v), want (x, nil)", n, err)
	}
	if n, err := oneForkName("rm", usage, nil); n != "" || err != nil {
		t.Errorf("oneForkName(0) = (%q, %v), want (\"\", nil)", n, err)
	}
	if _, err := oneForkName("rm", usage, []string{"a", "b"}); err == nil || err.Error() != `Unexpected argument "b" for "coop fork rm" — Usage: `+usage+` — Help: coop help fork rm` {
		t.Errorf("oneForkName(2) should refuse the second name with the help page's usage, got %v", err)
	}
	// A dash word is an option, never a name: coop fork stop --bogus looked for a fork called --bogus.
	if _, err := oneForkName("stop", "coop fork stop <name>", []string{"--bogus"}); err == nil || err.Error() != `Unknown option "--bogus" for "coop fork stop" — See available options: coop help fork stop` {
		t.Errorf("oneForkName(--bogus) should refuse an unknown option, got %v", err)
	}
}

// rm/merge/stop/logs must reject a SECOND positional instead of acting on only one and reporting
// success. The check fires before any repo/clone work, so a bare app suffices.
func TestForkVerbsRejectSecondPositional(t *testing.T) {
	a := &Control{cfg: &config.Config{RepoOverride: t.TempDir()}}
	for verb, fn := range map[string]func([]string) (int, error){
		"rm": a.ForkRm, "merge": a.ForkMerge, "stop": a.ForkStop, "logs": a.ForkLogs,
		"review": a.ForkReview, "path": a.ForkPath, "open": a.ForkOpenEditor,
	} {
		code, err := fn([]string{"aaa", "bbb"})
		if code != 2 || err == nil || !strings.Contains(err.Error(), `Unexpected argument "bbb" for "coop fork `+verb+`"`) {
			t.Errorf("fork %s a b = (%d, %v), want (2, the second name refused)", verb, code, err)
		}
	}
}

// `coop fork rm` confirms before the unrecoverable delete: without --yes and no TTY it refuses and
// keeps the fork; --yes deletes. (The unmerged/dirty guard is separate — see TestForkRmSafe.)
func TestForkRmGate(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	a := &Control{cfg: &config.Config{RepoOverride: repo}}
	ws, err := forkspace.Setup(repo, "perf")
	if err != nil {
		t.Fatalf("forkspace.Setup: %v", err)
	}
	code, err := a.ForkRm([]string{"perf"}) // no --yes, no TTY → refuse
	if code != 2 || err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("fork rm without --yes = (%d, %v), want (2, a refusal naming --yes)", code, err)
	}
	if !pathExists(ws) {
		t.Error("a refused fork rm must not delete the fork")
	}
	if code, err := a.ForkRm([]string{"perf", "--yes"}); code != 0 || err != nil {
		t.Fatalf("fork rm --yes = (%d, %v), want (0, nil)", code, err)
	}
	if pathExists(ws) {
		t.Error("fork rm --yes should delete the fork")
	}
}

// Exactly one blank line separates every two sections of `coop fork rm`. At a terminal the answered
// delete question is a section of its own; --yes asks nothing, so the preview's closing blank line
// is the only one before what follows. A forced stop prints its own lines, a section too, before the
// result. A declined question keeps the fork and says so after one blank line.
func TestForkRmPrintsOneBlankLineBetweenSections(t *testing.T) {
	for _, tc := range []struct {
		name     string
		answer   string // typed at the terminal; "" passes --yes instead
		running  bool   // a leftover worker record, so --force stops the fork before deleting it
		wantCode int
		want     string
	}{
		{name: "--yes", want: "" +
			"Delete fork \"a\"\n" +
			"\n" +
			"  <ws>\n" +
			"\n" +
			"Will be permanently deleted:\n" +
			"  - Service containers, Docker volumes, and their stored data.\n" +
			"\n" +
			"✓ Deleted fork a\n"},
		{name: "--yes on a running fork", running: true, want: "" +
			"Delete fork \"a\"\n" +
			"\n" +
			"  <ws>\n" +
			"\n" +
			"co:op will:\n" +
			"  - Stop its running worker.\n" +
			"\n" +
			"Will be permanently deleted:\n" +
			"  - Service containers, Docker volumes, and their stored data.\n" +
			"\n" +
			"Stopping fork a\n" +
			"\n" +
			"✓ Fork a stopped\n" +
			"\n" +
			"✓ Deleted fork a\n"},
		{name: "answered", answer: "y", want: "" +
			"Delete fork \"a\"\n" +
			"\n" +
			"  <ws>\n" +
			"\n" +
			"Will be permanently deleted:\n" +
			"  - Service containers, Docker volumes, and their stored data.\n" +
			"\n" +
			"Delete this fork? [y/N] y\n" +
			"\n" +
			"✓ Deleted fork a\n"},
		{name: "answered on a running fork", answer: "y", running: true, want: "" +
			"Delete fork \"a\"\n" +
			"\n" +
			"  <ws>\n" +
			"\n" +
			"co:op will:\n" +
			"  - Stop its running worker.\n" +
			"\n" +
			"Will be permanently deleted:\n" +
			"  - Service containers, Docker volumes, and their stored data.\n" +
			"\n" +
			"Delete this fork? [y/N] y\n" +
			"\n" +
			"Stopping fork a\n" +
			"\n" +
			"✓ Fork a stopped\n" +
			"\n" +
			"✓ Deleted fork a\n"},
		{name: "declined", answer: "n", wantCode: 1, want: "" +
			"Delete fork \"a\"\n" +
			"\n" +
			"  <ws>\n" +
			"\n" +
			"Will be permanently deleted:\n" +
			"  - Service containers, Docker volumes, and their stored data.\n" +
			"\n" +
			"Delete this fork? [y/N] n\n" +
			"\n" +
			"Cancelled. The fork was kept.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := initRepo(t)
			ws, err := forkspace.Setup(repo, "a")
			if err != nil {
				t.Fatal(err)
			}
			// A runtime that does nothing, so only rm's and stop's own lines reach stderr.
			runtimeCLI := filepath.Join(t.TempDir(), "runtime")
			if err := os.WriteFile(runtimeCLI, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}, rt: runtime.Runtime{Name: runtimeCLI}}
			args := []string{"a"}
			if tc.answer == "" {
				args = append(args, "--yes")
			} else {
				// What the terminal shows: the question, then the answer typed after it, echoed.
				c.askDelete = func(question string) bool {
					fmt.Fprintf(os.Stderr, "%s [y/N] %s\n", question, tc.answer)
					return tc.answer == "y"
				}
			}
			if tc.running {
				if err := forkspace.WriteWorkerState(repo, "a", deadWorkerOf(bindTestFork(t, repo, "a"))); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--force")
			}
			var code int
			stderr := captureStderr(t, func() { code, err = c.ForkRm(args) })
			if code != tc.wantCode || (err != nil) != (tc.wantCode != 0) {
				t.Fatalf("ForkRm(%s) = (%d, %v), want exit %d\n%s", strings.Join(args, " "), code, err, tc.wantCode, stderr)
			}
			if got := strings.ReplaceAll(stderr, ws, "<ws>"); got != tc.want {
				t.Errorf("coop fork rm %s printed:\n%q\nwant:\n%q", strings.Join(args, " "), got, tc.want)
			}
			if kept := pathExists(ws); kept != (tc.wantCode != 0) {
				t.Errorf("coop fork rm %s: fork kept = %t, want %t", strings.Join(args, " "), kept, tc.wantCode != 0)
			}
		})
	}
}

// A service teardown that fails warns, and one blank line separates its warnings from the result:
// in rm, and in merge, which prints its blank line after an answer before the teardown so the two
// cannot stack.
func TestForkTeardownWarningsEndWithOneBlankLine(t *testing.T) {
	failing := filepath.Join(t.TempDir(), "runtime")
	if err := os.WriteFile(failing, []byte("#!/bin/sh\necho 'daemon down' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	warnings := "fork a: services its stopped runs left behind were not all removed"
	t.Run("rm", func(t *testing.T) {
		// Without --force a failed teardown keeps the fork (TestForkRmKeepsWorkItsServicesWrote);
		// with it the fork goes, after the warnings and their one blank line.
		repo := initRepo(t)
		ws, err := forkspace.Setup(repo, "a")
		if err != nil {
			t.Fatal(err)
		}
		c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}, rt: runtime.Runtime{Name: failing}}
		var code int
		stderr := captureStderr(t, func() { code, err = c.ForkRm([]string{"a", "--yes", "--force"}) })
		if code != 0 || err != nil {
			t.Fatalf("ForkRm = (%d, %v)\n%s", code, err, stderr)
		}
		got := strings.ReplaceAll(stderr, ws, "<ws>")
		head := "Delete fork \"a\"\n\n  <ws>\n\nWill be permanently deleted:\n  - Service containers, Docker volumes, and their stored data.\n\n"
		if !strings.HasPrefix(got, head+warnings) || !strings.HasSuffix(got, "or volumes\n\n✓ Deleted fork a\n") || strings.Contains(got, "\n\n\n") {
			t.Errorf("coop fork rm with a failing teardown printed:\n%q", got)
		}
	})
	t.Run("merge", func(t *testing.T) {
		repo := initRepo(t)
		ws, err := forkspace.Setup(repo, "a")
		if err != nil {
			t.Fatal(err)
		}
		writeTaskFile(t, filepath.Join(ws, "a.txt"), "a\n")
		git(t, ws, "add", "-A")
		git(t, ws, "commit", "-qm", "a")
		c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}, rt: runtime.Runtime{Name: failing}}
		var code int
		stderr := captureStderr(t, func() { code, err = c.ForkMerge([]string{"a", "--yes"}) })
		if code != 0 || err != nil {
			t.Fatalf("ForkMerge = (%d, %v)\n%s", code, err, stderr)
		}
		if !strings.Contains(stderr, "✓ Merged fork a into main\n\n"+warnings) || !strings.HasSuffix(stderr, "or volumes\n\n✓ Deleted fork a\n") || strings.Contains(stderr, "\n\n\n") {
			t.Errorf("coop fork merge with a failing teardown printed:\n%q", stderr)
		}
	})
}

// A service with a writable bind can write to the fork until it stops, after rm checked the fork for
// work. So rm keeps the fork when its teardown failed, or when work appeared while its services
// stopped: tracked or untracked, in the fork or in a submodule. --force still deletes it.
func TestForkRmKeepsWorkItsServicesWrote(t *testing.T) {
	writer := func(t *testing.T, path, body string, exit int) string {
		t.Helper()
		script := filepath.Join(t.TempDir(), "runtime")
		body = "#!/bin/sh\nprintf '%s' " + strconv.Quote(body) + " > " + strconv.Quote(path) + "\nexit " + strconv.Itoa(exit) + "\n"
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return script
	}
	for _, tc := range []struct {
		name, file string // file, relative to the fork, a service writes during teardown
		submodule  bool
		exit       int // the runtime's exit status: 1 is a teardown that failed
	}{
		{name: "untracked in the fork", file: "late.txt"},
		{name: "tracked in the fork", file: "README.md"},
		{name: "untracked in a submodule", file: "child/late.txt", submodule: true},
		{name: "teardown failed", file: "unrelated.tmp", exit: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := initRepo(t)
			if tc.submodule {
				child := initRepo(t)
				git(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", "--quiet", child, "child")
				git(t, repo, "commit", "-qam", "module")
			}
			ws, err := forkspace.Setup(repo, "a")
			if err != nil {
				t.Fatal(err)
			}
			if tc.submodule {
				git(t, ws, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--quiet")
			}
			if tc.exit != 0 {
				// The runtime writes outside the fork, so only the failed teardown can keep it.
				tc.file = filepath.Join(t.TempDir(), tc.file)
			} else {
				tc.file = filepath.Join(ws, tc.file)
			}
			rt := runtime.Runtime{Name: writer(t, tc.file, "written while services stopped\n", tc.exit)}
			c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}, rt: rt}
			var code int
			captureStderr(t, func() { code, err = c.ForkRm([]string{"a", "--yes"}) })
			if code == 0 || err == nil || !strings.Contains(err.Error(), "fork a was kept") || !strings.Contains(err.Error(), "--force") {
				t.Fatalf("ForkRm = (%d, %v), want the fork kept", code, err)
			}
			if !pathExists(ws) {
				t.Fatal("the fork was deleted with the work its services wrote")
			}
			captureStderr(t, func() { code, err = c.ForkRm([]string{"a", "--yes", "--force"}) })
			if code != 0 || err != nil || pathExists(ws) {
				t.Fatalf("ForkRm --force = (%d, %v), fork kept = %v; want it deleted", code, err, pathExists(ws))
			}
		})
	}
}

func TestForkRmConfirmsBeforeForcedStop(t *testing.T) {
	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "perf")
	if err != nil {
		t.Fatal(err)
	}
	if err := forkspace.WritePid(repo, "perf", os.Getpid(), testWorkerGeneration); err != nil {
		t.Fatal(err)
	}
	a := &Control{cfg: &config.Config{RepoOverride: repo}}
	code, err := a.ForkRm([]string{"perf", "--force"})
	if code != 2 || err == nil || !strings.Contains(err.Error(), "Confirmation required") || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("forced fork rm without confirmation = (%d, %v), want refusal naming --yes", code, err)
	}
	if !pathExists(ws) || forkspace.RunningPid(repo, "perf") != os.Getpid() {
		t.Fatal("unconfirmed forced fork rm stopped its worker or deleted the workspace")
	}
}

func TestForkRmRechecksLifecycleAfterConfirmation(t *testing.T) {
	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "race")
	if err != nil {
		t.Fatal(err)
	}
	a := &Control{cfg: &config.Config{RepoOverride: repo}}
	got := runForkCommandAcrossLockedMutation(t, repo, "race", func() (int, error) {
		return a.ForkRm([]string{"race", "--yes"})
	}, func() {
		if err := forkspace.WritePid(repo, "race", os.Getpid(), testWorkerGeneration); err != nil {
			t.Fatal(err)
		}
	})
	if got.code != 1 || got.err == nil || !strings.Contains(got.err.Error(), "started while awaiting confirmation") {
		t.Fatalf("fork rm after lifecycle change = (%d, %v), want retryable refusal", got.code, got.err)
	}
	if !pathExists(ws) {
		t.Fatal("fork rm deleted a workspace that became reserved while confirmation was open")
	}
}

func TestForkRmRefusesReplacementAfterConfirmation(t *testing.T) {
	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "replacement")
	if err != nil {
		t.Fatal(err)
	}
	a := &Control{cfg: &config.Config{RepoOverride: repo}}
	marker := filepath.Join(ws, "replacement.txt")
	got := runForkCommandAcrossLockedMutation(t, repo, "replacement", func() (int, error) {
		return a.ForkRm([]string{"replacement", "--force", "--yes"})
	}, func() {
		if err := os.RemoveAll(ws); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(ws, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(marker, []byte("keep\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	if got.code != 1 || got.err == nil || !strings.Contains(got.err.Error(), "was replaced") {
		t.Fatalf("fork rm after replacement = (%d, %v), want replacement refusal", got.code, got.err)
	}
	if !pathExists(marker) {
		t.Fatal("fork rm deleted the replacement workspace")
	}
}

func TestForkRmRefusesSymlinkReplacementAfterConfirmation(t *testing.T) {
	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "replacement")
	if err != nil {
		t.Fatal(err)
	}
	a := &Control{cfg: &config.Config{RepoOverride: repo}}
	moved := ws + "-moved"
	marker := filepath.Join(moved, "replacement.txt")
	got := runForkCommandAcrossLockedMutation(t, repo, "replacement", func() (int, error) {
		return a.ForkRm([]string{"replacement", "--force", "--yes"})
	}, func() {
		if err := os.Rename(ws, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(moved, ws); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(marker, []byte("keep\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	if got.code != 1 || got.err == nil || !strings.Contains(got.err.Error(), "was replaced") {
		t.Fatalf("fork rm after symlink replacement = (%d, %v), want replacement refusal", got.code, got.err)
	}
	if !pathExists(marker) {
		t.Fatal("fork rm followed and deleted the symlink replacement")
	}
}

func TestForkRmRefusesTaskAuthorityAddedAfterConfirmation(t *testing.T) {
	repo, ws, _, identity, control := prepareForkTaskCandidate(t, "authority-race")
	control.cfg.RepoOverride = repo
	assignments, err := tasks.ForkAssignments(repo, identity)
	if err != nil || len(assignments) != 1 || assignments[0].Record.Fork == nil {
		t.Fatalf("candidate assignments = %+v, err=%v", assignments, err)
	}
	owner := *assignments[0].Record.Fork
	got := runForkCommandAcrossLockedMutation(t, repo, identity.Name, func() (int, error) {
		return control.ForkRm([]string{identity.Name, "--force", "--yes"})
	}, func() {
		proposal := tasks.ForkTaskProposal{
			Version: 1, ID: strings.Repeat("d", 32), Kind: tasks.ForkProposalTask,
			Title: "Late discovered work", Context: "Found after the deletion confirmation was rendered.",
			Acceptance: "The late work remains visible and is never silently discarded.",
			Approach:   "Retry deletion only after reviewing the updated blast radius.",
			Subtasks:   []string{"review the late proposal"},
		}
		body, marshalErr := json.Marshal(proposal)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if writeErr := os.WriteFile(filepath.Join(tasks.ForkProposalOutbox(owner), proposal.ID+".json"), append(body, '\n'), 0o644); writeErr != nil {
			t.Fatal(writeErr)
		}
	})
	if got.code != 1 || got.err == nil || !strings.Contains(got.err.Error(), "task authority changed") {
		t.Fatalf("fork rm after proposal race = (%d, %v)", got.code, got.err)
	}
	if !pathExists(ws) {
		t.Fatal("fork rm discarded task authority added after confirmation")
	}
}

// The preview a person answers must name every consequence the snapshot found — grouped by what
// happens, what is lost for good, and what survives — and nothing it did not find.
func TestForkDestroyDescriptionNamesTaskBlastRadius(t *testing.T) {
	preview := ForkDestroyDescription(true, true, true, tasks.ForkTaskStateSummary{
		Assignments: 2, Candidate: true, PreparedProposals: 1, PendingProposals: 2, ImportedReceipts: 3,
	})
	rendered := strings.Join(append(append(append([]string{}, preview.Will...), preview.Deleted...), preview.Kept...), "\n")
	for _, want := range []string{
		"Stop its running worker.",
		"Return 2 assigned tasks to the project queue.",
		"Uncommitted changes and unmerged commits.",
		"Service containers, Docker volumes, and their stored data.",
		"1 reviewed set of changes waiting to merge.",
		"3 proposed tasks not yet added to the project.",
		"3 tasks already added to the project.",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("destroy preview lost %q:\n%s", want, rendered)
		}
	}

	// A clean, stopped fork with no task authority promises nothing it did not observe — but its
	// services and their data still go, so that loss is never omitted.
	quiet := ForkDestroyDescription(false, false, false, tasks.ForkTaskStateSummary{})
	if len(quiet.Will) != 0 || len(quiet.Kept) != 0 {
		t.Errorf("a clean fork must promise no actions and keep nothing: %+v", quiet)
	}
	if len(quiet.Deleted) != 1 || !strings.Contains(quiet.Deleted[0], "Service containers") {
		t.Errorf("service data is always part of the loss: %+v", quiet.Deleted)
	}

	// A task whose folder was deleted since the fork took it does not go back to the queue.
	replaced := ForkDestroyDescription(false, false, false, tasks.ForkTaskStateSummary{
		Assignments: 3, AssignedTasks: []string{"a", "b", "c"}, DeletedTasks: []string{"b", "c"},
	})
	if !slices.Equal(replaced.Will, []string{"Return 1 assigned task to the project queue.",
		"End its assignments of 2 tasks whose folders were deleted, and leave any new folders of those tasks as they are."}) {
		t.Errorf("preview with tasks whose folders were deleted = %q", replaced.Will)
	}
}

// `coop fork ls` UPDATED must reflect the fork's OWN activity, not the base commit time it inherited
// from the clone — a fresh fork off a year-old base shows ~its creation, not "1 year ago".
func TestForkUpdatedShowsOwnActivityNotInheritedBase(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	// Backdate the parent HEAD so an inherited base time would read as clearly stale.
	old := exec.Command("git", "-C", repo, "commit", "--allow-empty", "-qm", "old base")
	old.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		"GIT_AUTHOR_DATE=2020-01-01T00:00:00", "GIT_COMMITTER_DATE=2020-01-01T00:00:00")
	if out, err := old.CombinedOutput(); err != nil {
		t.Fatalf("backdate base: %v\n%s", err, out)
	}
	ws, err := forkspace.Setup(repo, "perf")
	if err != nil {
		t.Fatalf("forkspace.Setup: %v", err)
	}
	if got := forkUpdated(forkUpdatedAt(repo, forkspace.GitOut(repo, "rev-parse", "HEAD"), ws)); got != "just now" {
		t.Errorf("fresh fork UPDATED = %q, want its creation (just now), not the inherited 2020 base commit", got)
	}
	// Its own commit is what should show once it works, in the same words as the clone's age: a
	// listing taken a second later must not switch to git's "0 seconds ago".
	if err := os.WriteFile(filepath.Join(ws, "x.txt"), []byte("w\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, ws, "add", "-A")
	git(t, ws, "commit", "-qm", "fork work")
	if got := forkUpdated(forkUpdatedAt(repo, forkspace.GitOut(repo, "rev-parse", "HEAD"), ws)); got != "just now" {
		t.Errorf("fork with its own commit should show that commit's recent time as just now, got %q", got)
	}
}

// A listing asks Git once for a fork's changes and once for its newest own commit. A clock that ran
// backwards between two commits does not make the older one the newest.
func TestForkListingRunsFewGitCommandsPerFork(t *testing.T) {
	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "work")
	if err != nil {
		t.Fatal(err)
	}
	for _, commit := range []struct{ name, date string }{{"first", "2030-01-01T00:00:00Z"}, {"second", "2029-01-01T00:00:00Z"}} {
		if err := os.WriteFile(filepath.Join(ws, commit.name), []byte("w\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_COMMITTER_DATE", commit.date)
		git(t, ws, "add", "-A")
		git(t, ws, "commit", "-qm", commit.name)
	}
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")
	runs := countGit(t)
	if ins, del := forkspace.WorkspaceChanges(ws); ins != 2 || del != 0 {
		t.Errorf("changes = +%d −%d, want +2 −0", ins, del)
	}
	if got, want := forkUpdatedAt(repo, head, ws), time.Date(2029, 1, 1, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("updated at %s, want the newest commit's %s", got.UTC(), want)
	}
	got := slices.DeleteFunc(runs(), func(run string) bool { return !strings.Contains(run, " -C ") }) // the view's own config read
	if len(got) != 2 {
		t.Errorf("the changes and the update time took %d git runs, want 2:\n%s", len(got), strings.Join(got, "\n"))
	}
}

// A chat that commits nothing is still the fork's latest activity, and the listing names the target
// the fork runs, account included, not only its provider.
func TestForkLsShowsLastSessionAndSavedTarget(t *testing.T) {
	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "chat")
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveForkAgent(ws, "claude"); err != nil {
		t.Fatal(err)
	}
	if err := SaveForkTarget(ws, "claude@personal_backup"); err != nil {
		t.Fatal(err)
	}
	created := time.Now().Add(-3 * time.Hour)
	for _, path := range []string{forkAgentFile(ws), filepath.Join(ws, ".coop"), ws} {
		if err := os.Chtimes(path, created, created); err != nil {
			t.Fatal(err)
		}
	}
	if got := forkUpdated(forkUpdatedAt(repo, forkspace.GitOut(repo, "rev-parse", "HEAD"), ws)); got != "3 hours ago" {
		t.Fatalf("UPDATED of a fork untouched since its creation = %q, want 3 hours ago", got)
	}
	NoteForkStart(ws, false, true, nil) // an interactive session ended
	if got := forkUpdated(forkUpdatedAt(repo, forkspace.GitOut(repo, "rev-parse", "HEAD"), ws)); got != "just now" {
		t.Errorf("UPDATED right after a session that committed nothing = %q, want just now", got)
	}
	c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	if s := c.gatherForkStatus(repo, "chat", tasks.ReadProjectSnapshot(repo, nil)); s.Agent != "claude@personal_backup" {
		t.Errorf("listed agent = %q, want the saved target claude@personal_backup", s.Agent)
	}
}

// Plain coop fork rm of a fork whose merge found a conflict does not send the person to coop fork
// merge, which refuses until the loop rebases it: it names the loop.
func TestForkRmOfAConflictedForkNamesTheLoop(t *testing.T) {
	edit := func(t *testing.T, ws, id string) {
		writeTaskFile(t, filepath.Join(ws, "README.md"), "fork\n")
		git(t, ws, "commit", "-qam", "fork edits the readme\n\nCoop-Task: "+id)
	}
	repo, _, _, identity, c := prepareForkTaskCandidateHistory(t, "conflicted", false, edit, nil)
	c.cfg.RepoOverride = repo
	writeTaskFile(t, filepath.Join(repo, "README.md"), "parent\n")
	git(t, repo, "commit", "-qam", "parent edits the readme")
	if landed, err := mergeOneForTest(t, c, repo, "", identity.Name, false); landed || err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("merge = (%v, %v), want the conflict refusal", landed, err)
	}
	var block *ui.UsageError
	if code, err := c.ForkRm([]string{identity.Name}); code != 1 || !errors.As(err, &block) ||
		!slices.Contains(block.Rows, [2]string{"Rebase and review it:", "coop fork " + identity.Name + " --loop"}) ||
		slices.Contains(block.Rows, [2]string{"Merge it:", "coop fork merge " + identity.Name}) {
		t.Fatalf("coop fork rm of a conflicted fork = (%d, %v)", code, err)
	}
}

// A removed fork leaves no lock file behind, whether coop fork rm or merge's delete removed it. Only
// a landed fork's candidate history stays, on purpose (TestForkMergeAllReplaysZeroAheadLandBookkeeping);
// coop fork rm --gone removes a folder of lock files alone.
func TestRemovedForkLeavesNoLockFile(t *testing.T) {
	plain := initRepo(t)
	if _, err := forkspace.Setup(plain, "chat"); err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(plain, "chat")
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	c := &Control{cfg: &config.Config{RepoOverride: plain, ConfigDir: t.TempDir()}}
	if code, err := c.ForkRm([]string{"chat", "--yes"}); code != 0 || err != nil {
		t.Fatalf("coop fork rm = (%d, %v)", code, err)
	}
	if pathExists(forkspace.LockPath(plain, "chat")) {
		t.Fatal("coop fork rm left the fork's lock file")
	}

	repo, ws, _, identity, landing := prepareForkTaskCandidate(t, "gone")
	result, err := landing.mergeOne(repo, gatePlan{}, identity.Name, false)
	t.Cleanup(result.approval.close)
	if err != nil || !result.landed {
		t.Fatalf("merge = %+v, %v", result, err)
	}
	if !pathExists(forkspace.LockPath(repo, identity.Name)) {
		t.Fatal("the fixture has no lock file, so this proves nothing")
	}
	if err := destroyLandedFork(runtime.Runtime{}, repo, identity.Name, result.approval); err != nil {
		t.Fatal(err)
	}
	if pathExists(ws) {
		t.Fatal("the fork survived its removal")
	}
	var left []string
	history := filepath.Join(forkspace.StateDir(repo), "candidate-history") + string(filepath.Separator)
	candidate := filepath.Join(forkspace.StateDir(repo), identity.Name+"."+string(identity.Generation)+".candidate")
	_ = filepath.WalkDir(forkspace.StateDir(repo), func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && !strings.HasPrefix(path, history) && !strings.HasPrefix(path, candidate) {
			left = append(left, path)
		}
		return nil
	})
	if len(left) > 0 {
		t.Fatalf("records other than the kept candidate history left after merge's delete: %q", left)
	}
}

func TestParseShortstat(t *testing.T) {
	ins, del := forkspace.ParseShortstat(" 3 files changed, 42 insertions(+), 7 deletions(-)")
	if ins != 42 || del != 7 {
		t.Errorf("ParseShortstat = (%d, %d), want (42, 7)", ins, del)
	}
	if ins, del := forkspace.ParseShortstat(""); ins != 0 || del != 0 {
		t.Errorf("ParseShortstat(empty) = (%d, %d), want (0, 0)", ins, del)
	}
}

func TestIndent(t *testing.T) {
	if got := indent("a\nb"); got != "  a\n  b" {
		t.Errorf("indent = %q, want %q", got, "  a\n  b")
	}
}

// --- git-backed lifecycle ---

func TestForkLifecycle(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)

	// forkspace.Setup clones + branches.
	ws, err := forkspace.Setup(repo, "perf")
	if err != nil {
		t.Fatalf("forkspace.Setup: %v", err)
	}
	if !pathExists(ws) {
		t.Fatalf("workspace %s not created", ws)
	}
	if got := gitBranch(ws); got != "perf" {
		t.Errorf("fork branch = %q, want %q", got, "perf")
	}
	// The fork must carry the parent's git identity so an agent can commit in it.
	if got := forkspace.GitOut(ws, "config", "user.email"); got != "t@t" {
		t.Errorf("fork git identity not propagated: user.email = %q, want %q", got, "t@t")
	}

	// A commit in the fork is "unmerged" from the parent's point of view.
	if err := os.WriteFile(filepath.Join(ws, "feature.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, ws, "add", "-A")
	git(t, ws, "commit", "-qm", "do the work")
	if !ForkUnmerged(repo, ws) {
		t.Error("fork with new commit should be unmerged")
	}

	// review fetches the branch into review/perf.
	if err := gitFetchInto(repo, ws, "perf"); err != nil {
		t.Fatalf("gitFetchInto: %v", err)
	}
	if forkspace.GitOut(repo, "rev-parse", "--verify", "-q", "review/perf") == "" {
		t.Error("review/perf ref not created")
	}

	// merge lands it; now it's merged.
	git(t, repo, "merge", "--no-edit", "review/perf")
	if ForkUnmerged(repo, ws) {
		t.Error("fork should be merged after git merge")
	}
	if !pathExists(filepath.Join(repo, "feature.txt")) {
		t.Error("merged file not present in parent repo")
	}

	// DestroyFork removes the workspace and the review ref.
	if err := DestroyFork(runtime.Runtime{}, repo, "perf", pinnedWorkspace(t, repo, "perf"), false); err != nil {
		t.Fatalf("DestroyFork: %v", err)
	}
	if pathExists(ws) {
		t.Error("workspace not removed")
	}
	if forkspace.GitOut(repo, "rev-parse", "--verify", "-q", "review/perf") != "" {
		t.Error("review/perf ref not removed")
	}
}

func TestForkCarriesGlobalIgnore(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t) // pins both config doors at empty files for this test
	// Your real GLOBAL gitignore is carried into the fork; a repo-local core.excludesfile is
	// IGNORED — it's agent-writable, so reading it would let a poisoned repo point us at a host
	// secret (e.g. ~/.ssh/id_rsa) and copy its content into the fork. (`--global` ignores -C.)
	ignore := filepath.Join(t.TempDir(), "ignore")
	if err := os.WriteFile(ignore, []byte("*.tmp\n.DS_Store\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "config", "--global", "core.excludesfile", ignore)
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("SECRET_TOKEN_xyz\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "config", "core.excludesfile", secret) // repo-local poison: must NOT be read

	ws, err := forkspace.Setup(repo, "ig")
	if err != nil {
		t.Fatalf("forkspace.Setup: %v", err)
	}
	excl, err := os.ReadFile(filepath.Join(ws, ".git", "info", "exclude"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(excl), "*.tmp") || !strings.Contains(string(excl), ".DS_Store") {
		t.Errorf("global ignore not carried into the fork's .git/info/exclude:\n%s", excl)
	}
	if strings.Contains(string(excl), "SECRET_TOKEN") {
		t.Fatalf("a repo-local core.excludesfile (a host secret) was read and copied into the fork:\n%s", excl)
	}
}

func TestForkCarriesSigningMaterials(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	git(t, repo, "config", "gpg.format", "ssh")
	git(t, repo, "config", "user.signingkey", "/home/me/.ssh/id_ed25519.pub")
	git(t, repo, "config", "commit.gpgsign", "true")

	ws, err := forkspace.Setup(repo, "s")
	if err != nil {
		t.Fatalf("forkspace.Setup: %v", err)
	}
	// The key + format travel so the rebase-on-land can sign. Read them from the fork's own
	// config file: the trusted git view deliberately carries neither key, so forkspace.GitOut cannot see them.
	forkConfig := func(key string) string {
		out, _ := exec.Command("git", "-C", ws, "config", "--get", key).Output()
		return strings.TrimSpace(string(out))
	}
	if got := forkConfig("gpg.format"); got != "ssh" {
		t.Errorf("gpg.format not propagated: %q", got)
	}
	if forkConfig("user.signingkey") == "" {
		t.Error("user.signingkey not propagated")
	}
	// commit.gpgsign must NOT be in the fork's local config, or the keyless box would
	// try to sign and every agent commit would fail.
	if got := forkspace.GitOut(ws, "config", "--local", "--get", "commit.gpgsign"); got != "" {
		t.Errorf("commit.gpgsign must not be copied to the fork's local config, got %q", got)
	}
}

func TestDetectEditor(t *testing.T) {
	// With no GUI editor reachable on PATH, fall back to $VISUAL, then $EDITOR.
	t.Setenv("PATH", t.TempDir()) // empty dir → none of code/cursor/zed/idea/subl found
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "myeditor")
	if got := detectEditor(); got != "myeditor" {
		t.Errorf("detectEditor() = %q, want %q ($EDITOR fallback)", got, "myeditor")
	}
	t.Setenv("VISUAL", "myvisual")
	if got := detectEditor(); got != "myvisual" {
		t.Errorf("detectEditor() = %q, want %q ($VISUAL beats $EDITOR)", got, "myvisual")
	}
}

func TestResolveEditor(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t) // pins both config doors, so core.editor is only ever what we set below
	// Your GLOBAL core.editor is honored; a repo-local one is IGNORED — the repo is agent-writable,
	// so reading core.editor from it would let a poisoned repo point the editor at a planted binary
	// that runs on `coop fork review --open`. (`git config --global` ignores -C, writing the env file.)
	git(t, repo, "config", "--global", "core.editor", "zed --wait")
	git(t, repo, "config", "core.editor", "/tmp/evil --pwn") // repo-local: must NEVER be used
	t.Chdir(repo)

	// $COOP_EDITOR wins over everything.
	if got := resolveEditor("nvim"); got != "nvim" {
		t.Errorf("resolveEditor(COOP_EDITOR) = %q, want %q", got, "nvim")
	}
	// With no $COOP_EDITOR, the GLOBAL core.editor is honored — never the repo-local one.
	if got := resolveEditor(""); got != "zed --wait" {
		t.Errorf("resolveEditor = %q, want %q (must ignore the repo-local editor)", got, "zed --wait")
	}
	// With neither set, fall through to detection ($VISUAL; PATH has no GUI editor).
	git(t, repo, "config", "--global", "--unset", "core.editor")
	t.Setenv("PATH", t.TempDir())
	t.Setenv("EDITOR", "")
	t.Setenv("VISUAL", "myvisual")
	if got := resolveEditor(""); got != "myvisual" {
		t.Errorf("resolveEditor(fallback) = %q, want %q", got, "myvisual")
	}
}

// An editor path with a space works when quoted, as git runs the same core.editor.
func TestOpenInEditorHonorsQuotes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Application Support")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "args.txt")
	editor := filepath.Join(dir, "edit")
	if err := os.WriteFile(editor, []byte("#!/bin/sh\nprintf '%s|' \"$@\" > \""+out+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &Control{cfg: &config.Config{Editor: `"` + editor + `" -w`}}
	if code, err := a.openInEditor("/the/fork", "demo"); err != nil || code != 0 {
		t.Fatalf("openInEditor = (%d, %v), want (0, nil)", code, err)
	}
	if data, _ := os.ReadFile(out); string(data) != "-w|/the/fork|" {
		t.Errorf("editor arguments = %q, want %q", data, "-w|/the/fork|")
	}
}

func TestRunReviewCmd(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out.txt")
	// COOP_REVIEW_CMD runs via sh -c, but the fork name is environment data, never shell source.
	// Use command-substitution syntax here so a future interpolation would be immediately visible.
	name := `$(printf injected)`
	a := &Control{cfg: &config.Config{ReviewCmd: `printf '%s|%s' "$COOP_FORK_NAME" "$COOP_FORK_PATH" > ` + out}}
	if code, err := a.runReviewCmd(dir, "/the/fork", name, "review/demo"); err != nil || code != 0 {
		t.Fatalf("runReviewCmd = (%d, %v), want (0, nil)", code, err)
	}
	if data, _ := os.ReadFile(out); string(data) != name+"|/the/fork" {
		t.Errorf("COOP_REVIEW_CMD env not passed literally: got %q, want %q", data, name+"|/the/fork")
	}
}

// `coop fork logs <unknown>` must error like `fork path`/`fork review`, not exit 0 silently.
func TestForkLogsUnknownErrors(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	a := &Control{cfg: &config.Config{RepoOverride: repo}}
	code, err := a.ForkLogs([]string{"nope"})
	if err == nil || code != 2 {
		t.Fatalf("ForkLogs(unknown) = (%d, %v), want a no-such-fork error", code, err)
	}
	if !strings.Contains(err.Error(), `No fork named "nope"`) {
		t.Errorf("error = %q, want it to name the missing fork", err)
	}
}

// Removing a fork must stop its sibling services, and must do it WHILE the fork's compose file
// still exists: teardown is driven by that file, so once the worktree is deleted DownServices
// finds nothing and silently no-ops. That ordering bug left a removed fork's containers running
// for five days, holding disk the whole time.
func TestDestroyForkStopsServicesBeforeRemovingTheWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	stubDir := t.TempDir()
	record := filepath.Join(stubDir, "invocations")
	// The stub stands in for the container runtime: it records its argv, and — the point of the
	// test — whether the compose file it was pointed at still existed when it ran.
	stub := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >>" + record + "\n" +
		"for a in \"$@\"; do\n" +
		"  case \"$a\" in *compose.yml)\n" +
		"    if [ -f \"$a\" ]; then printf 'compose-file-present\\n' >>" + record + "\n" +
		"    else printf 'compose-file-ALREADY-GONE\\n' >>" + record + "; fi ;;\n" +
		"  esac\n" +
		"done\n"
	if err := os.WriteFile(filepath.Join(stubDir, "stubruntime"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "svc")
	if err != nil {
		t.Fatalf("forkspace.Setup: %v", err)
	}
	compose := filepath.Join(ws, filepath.FromSlash(project.DefaultCompose))
	if err := os.MkdirAll(filepath.Dir(compose), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(compose, []byte("services:\n  db:\n    image: postgres:18.4-alpine\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// The compose file is uncommitted work, which only a forced removal deletes.
	if err := DestroyFork(runtime.Runtime{Name: "stubruntime"}, repo, "svc", pinnedWorkspace(t, repo, "svc"), true); err != nil {
		t.Fatalf("DestroyFork: %v", err)
	}

	got, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("the runtime was never invoked, so the fork's services were left running: %v", err)
	}
	calls := string(got)
	if !strings.Contains(calls, "down") {
		t.Errorf("DestroyFork did not bring the fork's services down:\n%s", calls)
	}
	if !strings.Contains(calls, "--volumes") {
		t.Errorf("a disposable fork's volumes were left behind:\n%s", calls)
	}
	if strings.Contains(calls, "compose-file-ALREADY-GONE") {
		t.Errorf("services were stopped AFTER the worktree was deleted, so the teardown was a no-op:\n%s", calls)
	}
	if !strings.Contains(calls, "compose-file-present") {
		t.Errorf("teardown never saw the fork's compose file:\n%s", calls)
	}
	if pathExists(ws) {
		t.Error("workspace was not removed")
	}
}

// A fork's box.private volumes are named after its folder, so nothing removes them once the fork is
// gone: removing the fork takes them by the checkout label Coop gave them.
func TestDestroyForkRemovesItsPrivateFolderVolumes(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	stubDir := t.TempDir()
	record := filepath.Join(stubDir, "invocations")
	stub := "#!/bin/sh\nprintf '%s\\n' \"$*\" >>" + record + "\n"
	if err := os.WriteFile(filepath.Join(stubDir, "stubruntime"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "private")
	if err != nil {
		t.Fatalf("forkspace.Setup: %v", err)
	}
	// Listed in the fork's own project file only, as an agent in the fork might have added it.
	file := filepath.Join(ws, filepath.FromSlash(project.File))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("box:\n  private: [node_modules]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	canon, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}

	if err := DestroyFork(runtime.Runtime{Name: "stubruntime"}, repo, "private", pinnedWorkspace(t, repo, "private"), true); err != nil {
		t.Fatalf("DestroyFork: %v", err)
	}
	if got, _ := os.ReadFile(record); !strings.Contains(string(got), "volume ls -q --filter label="+box.LabelPrivateCheckout+"="+canon+"\n") {
		t.Errorf("removing the fork did not look for its box.private volumes:\n%s", got)
	}
}

func TestRecoverOrphanedGenerationAfterWorkspaceDestroy(t *testing.T) {
	repo := initRepo(t)
	if _, err := forkspace.Setup(repo, "orphaned"); err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(repo, "orphaned")
	if err != nil {
		t.Fatal(err)
	}
	oldIdentity, err := forkspace.EnsureGenerationLocked(repo, "orphaned")
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	// Simulate process death after Destroy completed but before generation cleanup.
	if err := forkspace.Destroy(repo, "orphaned", pinnedWorkspace(t, repo, "orphaned")); err != nil {
		t.Fatal(err)
	}
	unlock, err = forkspace.LockState(repo, "orphaned")
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := RecoverOrphanedGenerationLocked(repo, "orphaned", false)
	unlock()
	if err != nil || !recovered {
		t.Fatalf("orphaned generation recovery = %v, %v", recovered, err)
	}
	if _, ok, err := forkspace.ReadGeneration(repo, "orphaned"); err != nil || ok {
		t.Fatalf("old generation survives: ok=%v err=%v", ok, err)
	}
	if _, err := forkspace.Setup(repo, "orphaned"); err != nil {
		t.Fatal(err)
	}
	unlock, err = forkspace.LockState(repo, "orphaned")
	if err != nil {
		t.Fatal(err)
	}
	newIdentity, err := forkspace.EnsureGenerationLocked(repo, "orphaned")
	unlock()
	if err != nil || newIdentity == oldIdentity {
		t.Fatalf("recreated generation = %+v, err=%v, old=%+v", newIdentity, err, oldIdentity)
	}
}

// A fork whose workspace vanished while it held an assignment (deleted by hand, or the agent ran
// `git clean -fdx`) must not keep its canonical tasks fork-owned forever: a missing workspace/outbox
// counts as no pending proposals, --force returns the tasks, and without --force the refusal names
// the remedy.
func TestRecoverOrphanedGenerationReturnsHeldTasksOnlyWithForce(t *testing.T) {
	repo := initRepo(t)
	root := filepath.Join(repo, tasks.TasksRoot)
	if err := tasks.ScaffoldStateDirs(root); err != nil {
		t.Fatal(err)
	}
	taskDir := filepath.Join(root, tasks.StateTodo, "held-task")
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "task.md"), []byte("# Held task\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := forkspace.Setup(repo, "vanished")
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(repo, "vanished")
	if err != nil {
		t.Fatal(err)
	}
	identity, err := forkspace.EnsureGenerationLocked(repo, "vanished")
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	assignment, err := tasks.AssignForkTask([]string{root}, tasks.ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: ws,
		BaselineHead: forkspace.GitOut(ws, "rev-parse", "HEAD"),
		LeaseOwner:   tasks.TaskLeaseOwner{RunID: "test", PID: os.Getpid(), Provider: "codex", Target: "codex"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	if err := forkspace.Destroy(repo, "vanished", pinnedWorkspace(t, repo, "vanished")); err != nil {
		t.Fatal(err)
	}

	unlock, err = forkspace.LockState(repo, "vanished")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if recovered, err := RecoverOrphanedGenerationLocked(repo, "vanished", false); recovered || err == nil ||
		!strings.Contains(err.Error(), "canonical task authority") || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("recovery without --force = %v, %v; want a refusal naming --force", recovered, err)
	}
	if item, ok, err := tasks.CurrentTask(root, "held-task"); err != nil || !ok || item.State != tasks.StateInProgress {
		t.Fatalf("refused recovery moved the task: %+v, ok=%v, err=%v", item, ok, err)
	}
	if recovered, err := RecoverOrphanedGenerationLocked(repo, "vanished", true); !recovered || err != nil {
		t.Fatalf("recovery with --force = %v, %v; want the generation recovered", recovered, err)
	}
	if item, ok, err := tasks.CurrentTask(root, "held-task"); err != nil || !ok || item.State != tasks.StateTodo {
		t.Fatalf("held task after forced recovery = %+v, ok=%v, err=%v; want it back in todo", item, ok, err)
	}
	if _, owned, err := tasks.ReadTaskOwnerRecord(root, "held-task"); err != nil || owned {
		t.Fatalf("held task still owned after forced recovery: owned=%v err=%v", owned, err)
	}
	if _, ok, err := forkspace.ReadGeneration(repo, "vanished"); err != nil || ok {
		t.Fatalf("orphaned generation survives: ok=%v err=%v", ok, err)
	}
}

// Parent status intentionally does not inspect children. Both the early refusal
// and the locked recheck must protect work two levels below that parent.
func TestForkRmKeepsSubmoduleWork(t *testing.T) {
	for _, mode := range []string{"tracked", "untracked"} {
		for _, phase := range []string{"before confirmation", "under lock"} {
			t.Run(mode+"/"+phase, func(t *testing.T) {
				leafSource, middleSource, repo := initRepo(t), initRepo(t), initRepo(t)
				git(t, middleSource, "-c", "protocol.file.allow=always", "submodule", "add", "--quiet", leafSource, "leaf")
				git(t, middleSource, "commit", "-qam", "nested module")
				git(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", "--quiet", middleSource, "middle")
				git(t, repo, "commit", "-qam", "module")
				ws, err := forkspace.Setup(repo, "nested")
				if err != nil {
					t.Fatal(err)
				}
				git(t, ws, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive", "--quiet")
				child := filepath.Join(ws, "middle", "leaf")
				name := "README.md"
				if mode == "untracked" {
					name = "untracked.txt"
				}
				path := filepath.Join(child, name)
				mutate := func() {
					if err := os.WriteFile(path, []byte("keep child work\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					if gitDirty(ws) {
						t.Fatal("fixture parent status already sees child work")
					}
				}

				control := &Control{cfg: &config.Config{RepoOverride: repo}}

				var code int
				if phase == "before confirmation" {
					mutate()
					code, err = control.ForkRm([]string{"nested"})
					if code != 1 || err == nil || !strings.Contains(err.Error(), "--force") {
						t.Fatalf("child work reached confirmation: (%d, %v)", code, err)
					}
				} else {
					got := runForkCommandAcrossLockedMutation(t, repo, "nested", func() (int, error) {
						return control.ForkRm([]string{"nested", "--yes"})
					}, mutate)
					if got.code != 1 || got.err == nil || !strings.Contains(got.err.Error(), "Git work changed") {
						t.Fatalf("locked recheck missed child work: (%d, %v)", got.code, got.err)
					}
				}
				contents, err := os.ReadFile(path)
				if err != nil || string(contents) != "keep child work\n" {
					t.Fatalf("child work was lost: %q, %v", contents, err)
				}
			})
		}
	}
}

// A fork with only leftover state asks like every other destroy gate: a capitalised question, and
// one blank line after it is answered (none with --yes, which asks nothing).
func TestForkRmLeftoverStateQuestion(t *testing.T) {
	for _, tc := range []struct{ answer, want string }{
		{"", "✓ Removed leftover state for fork a\n"},
		{"y", "Remove orphaned fork state a? [y/N] y\n\n✓ Removed leftover state for fork a\n"},
	} {
		repo := initRepo(t)
		ws, err := forkspace.Setup(repo, "a")
		if err != nil {
			t.Fatal(err)
		}
		unlock, err := forkspace.LockState(repo, "a")
		if err != nil {
			t.Fatal(err)
		}
		_, err = forkspace.EnsureGenerationLocked(repo, "a")
		unlock()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(ws); err != nil {
			t.Fatal(err)
		}
		c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
		args := []string{"a"}
		if tc.answer == "" {
			args = append(args, "--yes")
		} else {
			c.askDelete = func(question string) bool {
				fmt.Fprintf(os.Stderr, "%s [y/N] %s\n", question, tc.answer)
				return true
			}
		}
		var code int
		stderr := captureStderr(t, func() { code, err = c.ForkRm(args) })
		if code != 0 || err != nil || stderr != tc.want {
			t.Errorf("ForkRm(%s) = (%d, %v), printed %q, want %q", strings.Join(args, " "), code, err, stderr, tc.want)
		}
	}
}

// A stop that is part of rm --force deletes the fork right after, so it never tells the person to
// continue it; a plain coop fork stop still does.
func TestStopBeforeDestroyGivesNoContinueHint(t *testing.T) {
	for _, destroy := range []bool{true, false} {
		repo := initRepo(t)
		ws, err := forkspace.Setup(repo, "a")
		if err != nil {
			t.Fatal(err)
		}
		if err := SaveForkAgent(ws, "claude"); err != nil {
			t.Fatal(err)
		}
		if err := forkspace.WriteWorkerState(repo, "a", deadWorkerOf(bindTestFork(t, repo, "a"))); err != nil {
			t.Fatal(err)
		}
		runtimeCLI := filepath.Join(t.TempDir(), "runtime")
		if err := os.WriteFile(runtimeCLI, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}, rt: runtime.Runtime{Name: runtimeCLI}}
		var code int
		stderr := captureStderr(t, func() {
			if destroy {
				code, err = c.ForkRm([]string{"a", "--force", "--yes"})
			} else {
				code, err = c.ForkStop([]string{"a"})
			}
		})
		if code != 0 || err != nil {
			t.Fatalf("destroy=%v: exit %d, %v\n%s", destroy, code, err, stderr)
		}
		if hint := strings.Contains(stderr, "Continue: coop fork a --loop -d\n"); hint == destroy {
			t.Errorf("destroy=%v: Continue hint shown = %v\n%s", destroy, hint, stderr)
		}
	}
}

// A stop that finds no note of how the loop was started (one that could not be written) names no
// target: a bare coop fork runs the fork's saved target, and a line that named only the agent would
// switch the fork to that agent's default model and account.
// The loop it stops ran in the background, so the line says -d.
func TestForkStopWithoutANoteResumesTheSavedTarget(t *testing.T) {
	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveForkAgent(ws, "claude"); err != nil {
		t.Fatal(err)
	}
	if err := SaveForkTarget(ws, "claude:haiku@personal"); err != nil {
		t.Fatal(err)
	}
	if err := forkspace.WriteWorkerState(repo, "a", deadWorkerOf(bindTestFork(t, repo, "a"))); err != nil {
		t.Fatal(err)
	}
	runtimeCLI := filepath.Join(t.TempDir(), "runtime")
	if err := os.WriteFile(runtimeCLI, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}, rt: runtime.Runtime{Name: runtimeCLI}}
	var code int
	stderr := captureStderr(t, func() { code, err = c.ForkStop([]string{"a"}) })
	if code != 0 || err != nil || !strings.Contains(stderr, "  Continue: coop fork a --loop -d\n") {
		t.Fatalf("fork stop = (%d, %v), want it to resume the saved target in the background:\n%s", code, err, stderr)
	}
	if strings.Contains(stderr, "claude") {
		t.Errorf("the stop line names an agent, which would switch the fork to its default model:\n%s", stderr)
	}
}

// A detached start forwards every queue to its worker and notes how to continue the loop, queues and
// network flags included, and coop fork stop repeats that: the stop used to name only the fork's
// agent, so a pasted resume took every project queue on the default network.
func TestForkStopRepeatsHowItsLoopWasStarted(t *testing.T) {
	if !forkspace.StableProcToken(forkspace.ProcStartToken(os.Getpid())) {
		t.Skip("kernel process identity unavailable")
	}
	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveForkAgent(ws, "claude"); err != nil {
		t.Fatal(err)
	}
	identity := bindTestFork(t, repo, "a")
	args := filepath.Join(t.TempDir(), "worker-args")
	t.Setenv(testWorkerArgsEnv, args)
	runtimeCLI := filepath.Join(t.TempDir(), "runtime")
	if err := os.WriteFile(runtimeCLI, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}, rt: runtime.Runtime{Name: runtimeCLI}}
	queues := []string{"/repo/web/.agent/tasks", "/repo/.agent/tasks"}
	network := []string{"--egress", "filtered", "--allow-domain", "proxy.golang.org"}
	resume := "coop fork a claude --loop --tasks /repo/web/.agent/tasks --tasks /repo/.agent/tasks --egress filtered --allow-domain proxy.golang.org"
	var code int
	started := captureStderr(t, func() {
		code, err = c.DetachForkLoop(repo, "a", "claude", queues, "", "haiku", "", "", nil, network, resume, identity)
	})
	if code != 0 || err != nil {
		t.Fatalf("detached start = (%d, %v)", code, err)
	}
	// The banner names the whole target the fork saved, as coop fork ls does, not the bare provider.
	if !strings.Contains(started, "  Agent: claude:haiku\n") {
		t.Errorf("start banner lost the model:\n%s", started)
	}
	t.Cleanup(func() {
		if pathExists(forkspace.PidPath(repo, "a")) {
			_, _ = c.ForkStop([]string{"a"})
		}
	})
	// A real start exits right after detaching, and the system reaps its worker. Here this test is the
	// worker's parent, so it reaps it: a worker left a zombie would look alive to the stop.
	go func() {
		var status syscall.WaitStatus
		_, _ = syscall.Wait4(forkspace.RunningPid(repo, "a"), &status, 0, nil)
	}()
	wait.For(t, "the worker's command line", func() bool { return pathExists(args) })
	want := strings.Join(append([]string{"fork", "a", "claude:haiku", "--loop", "--_detached", "--tasks", queues[0], "--tasks", queues[1]}, network...), "\n") + "\n"
	if got, err := os.ReadFile(args); err != nil || string(got) != want {
		t.Errorf("worker command line = %q (%v), want %q", got, err, want)
	}
	stderr := captureStderr(t, func() { code, err = c.ForkStop([]string{"a"}) })
	if code != 0 || err != nil || !strings.Contains(stderr, "Continue: "+resume+"\n") {
		t.Fatalf("fork stop = (%d, %v), want it to continue the loop as it was started:\n%s", code, err, stderr)
	}
	if note := forkspace.ReadWorkerContinue(repo, "a"); note != "" {
		t.Errorf("the stop kept the note %q", note)
	}
}

func TestForkRmRefusesRetiredGeneration(t *testing.T) {
	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "retired")
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(ws)
	if err != nil {
		t.Fatal(err)
	}
	head := forkspace.GitOut(ws, "rev-parse", "HEAD")
	unlock, err := forkspace.LockState(repo, "retired")
	if err != nil {
		t.Fatal(err)
	}
	identity, err := forkspace.EnsureGenerationLocked(repo, "retired")
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	a := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	got := runForkCommandAcrossLockedMutation(t, repo, "retired", func() (int, error) {
		return a.ForkRm([]string{"retired", "--yes"})
	}, func() {
		if err := forkspace.RemoveGenerationIfMatchesLocked(repo, identity); err != nil {
			t.Fatal(err)
		}
	})
	if got.code != 1 || got.err == nil || !strings.Contains(got.err.Error(), "generation changed") {
		t.Fatalf("retired generation: (%d, %v)", got.code, got.err)
	}
	after, err := os.Stat(ws)
	if err != nil || !os.SameFile(before, after) || forkspace.GitOut(ws, "rev-parse", "HEAD") != head {
		t.Fatalf("workspace changed: %v", err)
	}
}

// A refused name is told the rule it broke, whichever one that is.
func TestInvalidForkNameStatesTheRuleItBroke(t *testing.T) {
	for name, want := range map[string]string{
		"a/b":      "Use letters, digits",
		"foo.lock": "end with '.' or '.lock'",
		"a..b":     "contain '..'",
		"foo.":     "end with '.' or '.lock'",
		"-foo":     "start with '.' or '-'",
		"logs":     "the name of a fork command",
	} {
		if got := InvalidForkName(name, "coop fork merge").Cause; !strings.Contains(got, want) {
			t.Errorf("InvalidForkName(%q) cause = %q, want it to say %q", name, got, want)
		}
	}
}
