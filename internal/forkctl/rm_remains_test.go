package forkctl

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// forkRemains lists what is left of fork name, the only fork of repo: its folder, a tree in the
// staging folder, any file in the records folder, and the listings that still name it (coop fork ls
// reads LifecycleNames, coop status --json the project snapshot).
func forkRemains(t *testing.T, repo, name string) []string {
	t.Helper()
	var left []string
	if pathExists(forkspace.Workspace(repo, name)) {
		left = append(left, "folder "+forkspace.Workspace(repo, name))
	}
	if staged, err := forkspace.StagedDiscards(repo, name); err != nil || len(staged) > 0 {
		left = append(left, "staged "+strings.Join(staged, ", "))
	}
	_ = filepath.WalkDir(forkspace.StateDir(repo), func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			left = append(left, "record "+path)
		}
		return nil
	})
	if names, err := forkspace.LifecycleNames(repo); err != nil || slices.Contains(names, name) {
		left = append(left, "listed by coop fork ls")
	}
	for _, fork := range tasks.ReadProjectSnapshot(repo, nil).Forks {
		if fork.Name == name {
			left = append(left, "listed by coop status --json")
		}
	}
	return left
}

// boundForkWithNotes makes fork name as a loop that stopped for a decision leaves it: a generation
// record, the note that continues its loop, and its log with its attempt marks.
func boundForkWithNotes(t *testing.T, repo, name string) (string, forkspace.Identity) {
	t.Helper()
	ws, err := forkspace.Setup(repo, name)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(repo, name)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := forkspace.EnsureGenerationLocked(repo, name)
	if err == nil {
		err = forkspace.WriteWorkerContinue(repo, name, "coop fork "+name+" --loop -d")
	}
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	log, err := forkspace.OpenLog(repo, name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := forkspace.OpenAttemptMarker(repo, forkspace.LogPath(repo, name), log); err != nil {
		t.Fatal(err)
	}
	if _, err := log.WriteString("the loop stopped for a decision\n"); err != nil {
		t.Fatal(err)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	for _, record := range []string{name + ".generation.json", name + ".continue", name + ".log", name + ".attempts", name + ".lock"} {
		if !pathExists(filepath.Join(forkspace.StateDir(repo), record)) {
			t.Fatalf("the fixture has no %s, so this proves nothing", record)
		}
	}
	return ws, identity
}

// coop fork rm removes the fork's folder and every record it had, the generation record, the
// continue note, the log, its attempt marks and the lock included, and nothing lists the fork after.
func TestForkRmLeavesNothingOfTheFork(t *testing.T) {
	repo := initRepo(t)
	boundForkWithNotes(t, repo, "done")
	c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	var code int
	var err error
	captureStderr(t, func() { code, err = c.ForkRm([]string{"done", "--force", "--yes"}) })
	if code != 0 || err != nil {
		t.Fatalf("coop fork rm = (%d, %v)", code, err)
	}
	if left := forkRemains(t, repo, "done"); len(left) > 0 {
		t.Fatalf("coop fork rm exited 0 and left: %q", left)
	}
}

// A folder that holds only empty folders, the lone .git a removed fork's folder can come back as,
// holds nothing to lose: coop fork rm takes it for a fork that is gone and removes it with the
// fork's records, without --force, whether or not the generation record is still there.
func TestForkRmRemovesAForkLeftAsAnEmptyShell(t *testing.T) {
	for _, generation := range []bool{true, false} {
		t.Run(map[bool]string{true: "with its generation", false: "without a generation"}[generation], func(t *testing.T) {
			repo := initRepo(t)
			ws := forkspace.Workspace(repo, "shell")
			if generation {
				ws, _ = boundForkWithNotes(t, repo, "shell")
			} else {
				unlock, err := forkspace.LockState(repo, "shell")
				if err != nil {
					t.Fatal(err)
				}
				unlock()
			}
			if err := os.RemoveAll(ws); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(ws, ".git", "objects"), 0o755); err != nil {
				t.Fatal(err)
			}
			if !forkspace.WorkspaceShell(repo, "shell") {
				t.Fatal("the fork's folder is no shell, so this proves nothing")
			}
			c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
			var code int
			var err error
			stderr := captureStderr(t, func() { code, err = c.ForkRm([]string{"shell", "--yes"}) })
			if code != 0 || err != nil || stderr != "✓ Removed leftover state for fork shell\n" {
				t.Fatalf("coop fork rm = (%d, %v), printed %q", code, err, stderr)
			}
			if left := forkRemains(t, repo, "shell"); len(left) > 0 {
				t.Fatalf("coop fork rm exited 0 and left: %q", left)
			}
		})
	}
}

// A name whose only leftover is its record of the last check run is a fork's remains, not an unknown
// fork: coop fork rm removes the record.
func TestForkRmRemovesALoneCheckRunRecord(t *testing.T) {
	repo := initRepo(t)
	if err := forkspace.WriteCheckRun(repo, "checked", []byte("{}\n")); err != nil {
		t.Fatal(err)
	}
	c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	var code int
	var err error
	stderr := captureStderr(t, func() { code, err = c.ForkRm([]string{"checked", "--yes"}) })
	if code != 0 || err != nil || stderr != "✓ Removed leftover state for fork checked\n" {
		t.Fatalf("coop fork rm = (%d, %v), printed %q", code, err, stderr)
	}
	if left := forkRemains(t, repo, "checked"); len(left) > 0 {
		t.Fatalf("coop fork rm exited 0 and left: %q", left)
	}
}

// A folder with a file in it is a fork, however little is left: it never counts as a shell.
func TestForkRmKeepsAShellWithAFileInIt(t *testing.T) {
	repo := initRepo(t)
	ws := forkspace.Workspace(repo, "kept")
	file := filepath.Join(ws, ".git", "objects", "pack", "kept.pack")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("objects\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if forkspace.WorkspaceGone(repo, "kept") {
		t.Fatal("a folder with a file in it counts as gone")
	}
	c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	var code int
	var err error
	captureStderr(t, func() { code, err = c.ForkRm([]string{"kept", "--yes"}) })
	if code != 1 || err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("coop fork rm = (%d, %v), want the guard that asks for --force", code, err)
	}
	if !pathExists(file) {
		t.Fatal("coop fork rm removed a file it was not asked to")
	}
}

// A removal that stops partway, here at a folder it may not write, has already moved the fork off
// its name: coop fork rm exits 1 and says how to finish, nothing lists the fork as one to work in,
// and the next coop fork rm finishes the removal.
func TestForkRmFinishesARemovalThatStoppedPartway(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes a folder it may not write")
	}
	repo := initRepo(t)
	ws, identity := boundForkWithNotes(t, repo, "partway")
	locked := filepath.Join(ws, "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "file"), []byte("held\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	unlockStaged := func() {
		staged, _ := forkspace.StagedDiscards(repo, "partway")
		for _, path := range append(staged, ws) {
			_ = os.Chmod(filepath.Join(path, "locked"), 0o755)
		}
	}
	t.Cleanup(unlockStaged)
	c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	var code int
	var err error
	captureStderr(t, func() { code, err = c.ForkRm([]string{"partway", "--force", "--yes"}) })
	block := requireBlock(t, code, err, 1)
	if block.Headline != "Fork partway was only partly removed" ||
		!slices.Equal(block.Rows, [][2]string{{"Finish removing it:", "coop fork rm partway"}}) {
		t.Fatalf("refusal = %#v", block)
	}
	if pathExists(ws) {
		t.Fatal("the fork's folder stayed at its name after a removal that stopped partway")
	}
	if names, err := forkspace.LifecycleNames(repo); err != nil || slices.Contains(names, "partway") {
		t.Fatalf("coop fork ls still lists the fork: %q, %v", names, err)
	}
	if staged, err := forkspace.StagedDiscards(repo, "partway"); err != nil || len(staged) != 1 {
		t.Fatalf("staged trees = %q, %v; want the rest of the fork", staged, err)
	}
	if current, ok, err := forkspace.ReadGeneration(repo, "partway"); err != nil || !ok || current != identity {
		t.Fatalf("generation after the stopped removal = %+v, %v, %v; want it kept for the next rm", current, ok, err)
	}

	unlockStaged()
	stderr := captureStderr(t, func() { code, err = c.ForkRm([]string{"partway", "--yes"}) })
	if code != 0 || err != nil || stderr != "✓ Removed leftover state for fork partway\n" {
		t.Fatalf("the second coop fork rm = (%d, %v), printed %q", code, err, stderr)
	}
	if left := forkRemains(t, repo, "partway"); len(left) > 0 {
		t.Fatalf("coop fork rm exited 0 and left: %q", left)
	}
}

// staleBox rewrites box's record to name a process that is gone, as a box whose coop was killed
// leaves it.
func staleBox(t *testing.T, repo string, box forkspace.ExecutionRecord) {
	t.Helper()
	observations, problems := forkspace.Executions(repo)
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	for _, observation := range observations {
		if observation.Record.ID != box.ID {
			continue
		}
		data, err := os.ReadFile(observation.Path())
		if err != nil {
			t.Fatal(err)
		}
		var record map[string]any
		if err := json.Unmarshal(data, &record); err != nil {
			t.Fatal(err)
		}
		record["pid"] = 2147483646
		if data, err = json.Marshal(record); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(observation.Path(), data, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatalf("no record of box %s", box.ID)
}

// While Coop has a box of the fork on record, coop fork rm removes nothing, not even with --force:
// it refuses before its question and names each box with the command that stops it. That holds for
// a fork whose folder is still there and for one whose folder is gone to a shell.
func TestForkRmNamesTheBoxesOfTheForkAndRemovesNothing(t *testing.T) {
	for _, shell := range []bool{false, true} {
		t.Run(map[bool]string{false: "folder", true: "shell"}[shell], func(t *testing.T) {
			repo := initRepo(t)
			ws, identity := boundForkWithNotes(t, repo, "perf")
			editor, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{
				Kind: forkspace.ExecutionForkACP, Role: forkspace.ExecutionRoleActive,
				Workspace: ws, Fork: &identity, SourceID: "editor",
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = forkspace.EndExecution(repo, editor) })
			wantHead := "Fork perf is still running"
			wantRows := [][2]string{{"Stop it:", "coop stop " + editor.ID[:8]}}
			if shell {
				// A box whose coop is gone, of the fork's folder, as a fork made again under its name sees it.
				staleBox(t, repo, editor)
				wantHead = "Fork perf has a stopped box left to clean up"
				if err := os.RemoveAll(ws); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(ws, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
			} else {
				interactive, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{
					Kind: forkspace.ExecutionForkInteractive, Role: forkspace.ExecutionRoleSandbox,
					Workspace: ws, Fork: &identity, SourceID: "terminal",
				})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = forkspace.EndExecution(repo, interactive) })
				staleBox(t, repo, interactive)
				observations, _ := forkspace.Executions(repo)
				wantRows = nil
				for _, observation := range observations {
					label := ui.Continuation
					if wantRows == nil {
						label = "Stop them:"
					}
					wantRows = append(wantRows, [2]string{label, "coop stop " + observation.Record.ID[:8]})
				}
			}
			before := forkRemains(t, repo, "perf")
			c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
			c.askDelete = func(string) bool {
				t.Error("coop fork rm asked to delete a fork with a box on record")
				return true
			}
			var code int
			captureStderr(t, func() { code, err = c.ForkRm([]string{"perf", "--force"}) })
			block := requireBlock(t, code, err, 1)
			if block.Headline != wantHead || !slices.Equal(block.Rows, wantRows) {
				t.Errorf("refusal = %#v, want %q with %q", block, wantHead, wantRows)
			}
			if after := forkRemains(t, repo, "perf"); !slices.Equal(after, before) {
				t.Errorf("a refused coop fork rm changed the fork:\nbefore %q\nafter  %q", before, after)
			}
		})
	}
}

// A tree an earlier removal of the fork left in the staging folder is the fork's own: coop fork rm
// removes it with the fork, as the refusal that names it says, instead of refusing the name.
func TestForkRmFinishesAnEarlierDiscardOfTheName(t *testing.T) {
	repo := initRepo(t)
	boundForkWithNotes(t, repo, "again")
	staged := filepath.Join(forkspace.StagedDiscardDir(repo), "again.0123456789abcdef")
	if err := os.MkdirAll(filepath.Join(staged, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staged, "left.txt"), []byte("left\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := forkspace.RequireForkNameAvailable(repo, "again"); err == nil || !strings.Contains(err.Error(), "coop fork rm again") {
		t.Fatalf("name check = %v, want the refusal that names coop fork rm again", err)
	}
	c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	var code int
	var err error
	captureStderr(t, func() { code, err = c.ForkRm([]string{"again", "--force", "--yes"}) })
	if code != 0 || err != nil {
		t.Fatalf("coop fork rm = (%d, %v)", code, err)
	}
	if left := forkRemains(t, repo, "again"); len(left) > 0 {
		t.Fatalf("coop fork rm exited 0 and left: %q", left)
	}
}

// A link at the fork's name is not the fork's folder: coop fork rm deletes nothing through it, and
// keeps the link, what it points at, and the fork's records.
func TestForkRmDeletesNothingThroughALinkAtTheForkName(t *testing.T) {
	repo := initRepo(t)
	ws, identity := boundForkWithNotes(t, repo, "linked")
	elsewhere := t.TempDir()
	kept := filepath.Join(elsewhere, "kept.txt")
	if err := os.WriteFile(kept, []byte("kept\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(ws); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, ws); err != nil {
		t.Fatal(err)
	}
	c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	var code int
	var err error
	captureStderr(t, func() { code, err = c.ForkRm([]string{"linked", "--force", "--yes"}) })
	if code == 0 || err == nil {
		t.Fatalf("coop fork rm through a link = (%d, %v), want a refusal", code, err)
	}
	if info, err := os.Lstat(ws); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link at the fork's name is gone: %v", err)
	}
	if !pathExists(kept) {
		t.Fatal("coop fork rm deleted a file through a link at the fork's name")
	}
	if current, ok, err := forkspace.ReadGeneration(repo, "linked"); err != nil || !ok || current != identity {
		t.Fatalf("generation = %+v, %v, %v; want it kept", current, ok, err)
	}
}

// A shell of empty folders at a name no generation claims is what a removal left, and a new fork of
// the name may take its place: recovery removes it, but not while a box is on record for its path.
func TestRecoverRemovesAShellNoGenerationClaims(t *testing.T) {
	repo := initRepo(t)
	ws := forkspace.Workspace(repo, "shell")
	recoverShell := func() (bool, error) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(ws, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		unlock, err := forkspace.LockState(repo, "shell")
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		return RecoverOrphanedGenerationLocked(repo, "shell", false)
	}
	if recovered, err := recoverShell(); recovered || err != nil || pathExists(ws) {
		t.Fatalf("recover = (%v, %v), folder kept %v; want the shell removed", recovered, err, pathExists(ws))
	}
	box, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{
		Kind: forkspace.ExecutionForkInteractive, Role: forkspace.ExecutionRoleSandbox,
		Workspace: ws, SourceID: "terminal",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = forkspace.EndExecution(repo, box) })
	if _, err := recoverShell(); err == nil || !forkspace.WorkspaceShell(repo, "shell") {
		t.Fatalf("recover with a box on record = %v; want a refusal that keeps the shell", err)
	}
}

// pinnedWorkspace is fork name's workspace as forkspace.Pin sees it, for a removal that deletes it.
func pinnedWorkspace(t *testing.T, repo, name string) os.FileInfo {
	t.Helper()
	info, err := os.Lstat(forkspace.Workspace(repo, name))
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// gonePendingMerge is a fork whose merge stopped right after the project took its commits, with its
// folder then gone. unlanded resets the project, as if the merge stopped before that. coop fork merge
// names coop fork rm for it.
func gonePendingMerge(t *testing.T, name string, unlanded bool) (repo, root string, identity forkspace.Identity, c *Control) {
	t.Helper()
	repo, ws, root, identity, c := prepareForkTaskCandidate(t, name)
	before := headOf(t, repo)
	c.afterLandFastForward = func() error { return errors.New("injected crash after parent fast-forward") }
	if landed, err := mergeOneForTest(t, c, repo, "", identity.Name, false); !landed || err == nil {
		t.Fatalf("first merge = (%v, %v), want a landed crash", landed, err)
	}
	c.afterLandFastForward = nil
	c.cfg.RepoOverride = repo
	if unlanded {
		git(t, repo, "reset", "-q", "--hard", before)
	}
	if err := os.RemoveAll(ws); err != nil {
		t.Fatal(err)
	}
	if code, err := c.ForkMerge([]string{name, "--yes"}); code != 2 || err == nil || !strings.Contains(err.Error(), "coop fork rm "+name) {
		t.Fatalf("merge of the gone fork = (%d, %v), want the rm advice", code, err)
	}
	return repo, root, identity, c
}

// coop fork merge cannot replay the journal of a fork whose folder is gone, since it rebases, fetches
// and reads the tasks' final files there, so coop fork rm ends it and says whether the fork's commits
// landed. The landed commits' review branch goes with it; the tasks, whose final files went with the
// folder, return to the queue with --force, as for any fork whose folder is gone, and rm finishes.
func TestForkRmEndsTheInterruptedMergeOfAGoneFork(t *testing.T) {
	for _, tc := range []struct {
		name     string
		unlanded bool
		note     string
		branch   bool // the review branch stays and refuses the first rm
	}{
		{"landed", false, "Ended the interrupted merge of fork landed: its commits are already in the project\n", false},
		{"unlanded", true, "Ended the interrupted merge of fork unlanded: nothing of it landed\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, root, identity, c := gonePendingMerge(t, tc.name, tc.unlanded)
			var code int
			var err error
			stderr := captureStderr(t, func() { code, err = c.ForkRm([]string{tc.name, "--yes"}) })
			want := "task authority"
			if tc.branch {
				want = "review branch"
			}
			if code != 1 || err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "merge") || !strings.Contains(stderr, tc.note) {
				t.Fatalf("coop fork rm %s = (%d, %v), want the %s refusal after the note\n%s", tc.name, code, err, want, stderr)
			}
			if pending, err := ForkHasPendingLand(repo, identity); err != nil || pending {
				t.Fatalf("the journal stays: %v, %v", pending, err)
			}
			_, branchErr := observed(repo, "rev-parse", "--verify", "--quiet", "refs/heads/review/"+tc.name)
			if (branchErr == nil) != tc.branch {
				t.Fatalf("review branch left = %v, want %v", branchErr == nil, tc.branch)
			}
			if tc.branch {
				git(t, repo, "branch", "-q", "-D", "review/"+tc.name)
			}
			stderr = captureStderr(t, func() { code, err = c.ForkRm([]string{tc.name, "--yes", "--force"}) })
			if code != 0 || err != nil {
				t.Fatalf("coop fork rm %s --force = (%d, %v)\n%s", tc.name, code, err, stderr)
			}
			if _, bound, err := forkspace.ReadGeneration(repo, tc.name); bound || err != nil {
				t.Errorf("generation record after rm = %v, %v", bound, err)
			}
			if item, ok := mustCurrentTask(t, root, "canonical-task"); !ok || item.State == tasks.StateDone || item.State == tasks.StateInProgress {
				t.Errorf("task after rm = %+v, ok=%v, want it back in the queue", item, ok)
			}
		})
	}
}
