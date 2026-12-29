package forkspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func committedSetupRepo(t *testing.T) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo := initRepo(t)
	gitIn(t, repo, "checkout", "-q", "-b", "main")
	gitIn(t, repo, "config", "user.email", "t@t")
	gitIn(t, repo, "config", "user.name", "T")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "README.md")
	gitIn(t, repo, "commit", "-qm", "base")
	return repo
}

func TestForkCloneDiskSpaceDiagnostic(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for _, why := range []string{"No space left on device", "Disk quota exceeded", "unrelated"} {
		if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\necho 'private-location: "+why+"' >&2\nexit 128\n"), 0700); err != nil {
			t.Fatal(err)
		}
		err := GitCloneContext(t.Context(), "source", "target", os.Environ())
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 128 || strings.Contains(err.Error(), "private-location") || strings.Contains(err.Error(), "Free space") != (why != "unrelated") {
			t.Errorf("diagnostic for %q: %v", why, err)
		}
	}
}

func TestSetupOwnsOrdinaryForkObjects(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := committedSetupRepo(t)
	gitIn(t, repo, "tag", "base")
	gitIn(t, repo, "tag", "work")
	gitIn(t, repo, "repack", "-ad")
	gitIn(t, repo, "commit", "--allow-empty", "-qm", "loose")
	ws, err := Setup(repo, "work")
	if err != nil {
		t.Fatal(err)
	}
	objects := filepath.Join(".git", "objects")
	var loose, packed bool
	err = filepath.WalkDir(filepath.Join(repo, objects), func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(repo, path)
		if err != nil {
			return err
		}
		a, err := entry.Info()
		if err != nil {
			return err
		}
		b, err := os.Stat(filepath.Join(ws, rel))
		if err != nil {
			return err
		}
		if os.SameFile(a, b) {
			t.Errorf("fork shares %s with parent", rel)
		}
		loose = loose || len(filepath.Base(filepath.Dir(rel))) == 2
		packed = packed || filepath.Ext(rel) == ".pack"
		return nil
	})
	if err != nil || !loose || !packed {
		t.Fatalf("inspect loose and packed objects: %v, loose=%v packed=%v", err, loose, packed)
	}
	for _, rev := range []string{"HEAD", "base", "refs/remotes/origin/main"} {
		got := GitOut(ws, "rev-parse", "--verify", rev)
		if got == "" || (rev == "base" && got != GitOut(repo, "rev-parse", "base")) || (rev != "base" && got != GitOut(repo, "rev-parse", "HEAD")) {
			t.Fatalf("wrong %s %q", rev, got)
		}
	}
}

func TestSetupAcceptsCloneAlreadyOnRequestedBranch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := committedSetupRepo(t)
	ws, err := Setup(repo, "main")
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if branch, err := gitOutputContext(context.Background(), ws, "symbolic-ref", "--short", "HEAD"); err != nil || branch != "main" {
		t.Fatalf("fork branch = %q, %v; want main", branch, err)
	}
	data, err := os.ReadFile(filepath.Join(ws, ".git", "info", "exclude"))
	if err != nil || !strings.Contains(string(data), ".coop/") ||
		!strings.Contains(string(data), "/"+GenerationMarkerName) {
		t.Fatalf("fork exclusion = %q, %v; want bookkeeping and identity markers", data, err)
	}
}

func TestPinnedSetupCarriesGlobalExcludesWithoutGitTemplates(t *testing.T) {
	repo := committedSetupRepo(t)
	ignore := filepath.Join(t.TempDir(), "ignore")
	if err := os.WriteFile(ignore, []byte("local-output\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "config", "--global", "core.excludesfile", ignore)
	commit, err := gitOutputContext(context.Background(), repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	ws, err := SetupPinnedContext(context.Background(), repo, "pinned", commit)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(ws, ".git", "info", "exclude"))
	if err != nil || !strings.Contains(string(data), "local-output\n") || !strings.Contains(string(data), ".coop/") {
		t.Fatalf("pinned fork exclusions = %q, %v", data, err)
	}
}

// With core.excludesfile unset, Git reads its default global ignore file ($XDG_CONFIG_HOME/git/ignore,
// else ~/.config/git/ignore), and a fork carries those patterns as it carries a configured file.
func TestSetupCarriesGitsDefaultGlobalIgnoreFile(t *testing.T) {
	repo := committedSetupRepo(t)
	home, xdg := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	for dir, pattern := range map[string]string{filepath.Join(home, ".config"): "home-junk\n", xdg: "xdg-junk\n"} {
		if err := os.MkdirAll(filepath.Join(dir, "git"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "git", "ignore"), []byte(pattern), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	exclude := func(name string) string {
		t.Helper()
		ws, err := Setup(repo, name)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(ws, ".git", "info", "exclude"))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if got := exclude("home"); !strings.Contains(got, "home-junk\n") || strings.Contains(got, "xdg-junk") {
		t.Fatalf("fork exclusions with only ~/.config/git/ignore = %q", got)
	}
	t.Setenv("XDG_CONFIG_HOME", xdg)
	if got := exclude("xdg"); !strings.Contains(got, "xdg-junk\n") || strings.Contains(got, "home-junk") {
		t.Fatalf("fork exclusions with XDG_CONFIG_HOME set = %q; its file wins", got)
	}
}

func TestSetupRefusesNameWhilePriorSessionWorkspaceIsStaged(t *testing.T) {
	repo := committedSetupRepo(t)
	ws, err := Setup(repo, "remote")
	if err != nil {
		t.Fatal(err)
	}
	identity := ensureTestGeneration(t, repo, "remote")
	handle, info, err := Pin(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	unlock, err := LockState(repo, "remote")
	if err != nil {
		t.Fatal(err)
	}
	record := WorkspaceReservation{
		Version: workspaceReservationVersion, Fork: identity,
		Kind: WorkspaceReservationRemoteSession, OwnerStoreID: testReservationStoreID, OwnerID: "remote_staged", CreatedAt: time.Now().UTC(),
	}
	if err := ReserveWorkspaceLocked(repo, record); err != nil {
		unlock()
		t.Fatal(err)
	}
	if _, err := StageWorkspaceDiscardLocked(repo, "remote", info); err != nil {
		unlock()
		t.Fatal(err)
	}
	if err := RemoveGenerationIfMatchesLocked(repo, identity); err != nil {
		unlock()
		t.Fatal(err)
	}
	_, setupErr := Setup(repo, "remote")
	unlock()
	if setupErr == nil || !strings.Contains(setupErr.Error(), "still being discarded") {
		t.Fatalf("Setup after interrupted discard = %v, want staged-discard refusal", setupErr)
	}
	if _, err := os.Lstat(ws); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused Setup left a replacement workspace: %v", err)
	}
}

func TestSetupRemovesCloneWhenBranchCannotBeCreated(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := committedSetupRepo(t)
	name := "bad..name"
	ws, err := Setup(repo, name)
	if err == nil || !strings.Contains(err.Error(), "check out fork branch") {
		t.Fatalf("Setup = %q, %v; want checkout error", ws, err)
	}
	if _, statErr := os.Lstat(ws); !os.IsNotExist(statErr) {
		t.Fatalf("incomplete workspace remains at %s: %v", ws, statErr)
	}
}

func TestSetupPinnedCommitAvoidsLocalHardlinks(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := committedSetupRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("selected\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "README.md")
	gitIn(t, repo, "commit", "-qm", "selected")
	pinned, err := gitOutputContext(context.Background(), repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "reset", "--hard", "-q", "HEAD^")
	marker := filepath.Join(t.TempDir(), "upload-pack-ran")
	gitIn(t, repo, "config", "uploadpack.packObjectsHook", "touch "+marker)

	ws, err := SetupPinnedContext(context.Background(), repo, "session", pinned)
	if err != nil {
		t.Fatal(err)
	}
	if head, err := gitOutputContext(context.Background(), ws, "rev-parse", "HEAD"); err != nil || head != pinned {
		t.Fatalf("workspace HEAD = %q, %v; want %s", head, err, pinned)
	}
	if origin, err := gitOutputContext(context.Background(), ws, "config", "--get", "remote.origin.url"); err != nil || origin != repo {
		t.Fatalf("origin = %q, %v; want %s", origin, err, repo)
	}
	if _, err := os.Lstat(filepath.Join(ws, ".git", "objects", "info", "alternates")); !os.IsNotExist(err) {
		t.Fatalf("workspace has a persistent object alternate: %v", err)
	}
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Fatalf("source upload-pack hook ran: %v", err)
	}
	sourceObject := filepath.Join(repo, ".git", "objects", pinned[:2], pinned[2:])
	workspaceObject := filepath.Join(ws, ".git", "objects", pinned[:2], pinned[2:])
	sourceInfo, sourceErr := os.Stat(sourceObject)
	workspaceInfo, workspaceErr := os.Stat(workspaceObject)
	if sourceErr != nil || workspaceErr != nil {
		t.Fatalf("inspect selected commit objects: source=%v workspace=%v", sourceErr, workspaceErr)
	}
	if os.SameFile(sourceInfo, workspaceInfo) {
		t.Fatal("session workspace hardlinked the selected object from the mutable source")
	}
}

func TestCheckoutNewBranchIgnoresRepositoryFSMonitor(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := committedSetupRepo(t)
	evil := filepath.Join(repo, ".git", "evil-fsmonitor")
	marker := evil + ".ran"
	if err := os.WriteFile(evil, []byte("#!/bin/sh\ntouch \"$0.ran\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "config", "core.fsmonitor", evil)
	if err := gitCheckoutNewBranchContext(context.Background(), repo, "safe"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(marker); err == nil {
		t.Fatal("hardened checkout executed the repository's core.fsmonitor")
	}
	_ = exec.Command("git", "-C", repo, "status", "--porcelain").Run()
	if _, err := os.Lstat(marker); err != nil {
		t.Fatal("positive control failed: raw git did not execute the planted core.fsmonitor")
	}
}

func TestRequiredForkMetadataFailuresAreReturned(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := committedSetupRepo(t)
	t.Run("identity destination", func(t *testing.T) {
		err := PropagateGitIdentity(repo, t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "set fork Git") {
			t.Fatalf("PropagateGitIdentity error = %v", err)
		}
	})
	t.Run("exclude wrong type", func(t *testing.T) {
		ws := t.TempDir()
		exclude := filepath.Join(ws, ".git", "info", "exclude")
		if err := os.MkdirAll(exclude, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := Exclude(ws, ".coop/"); err == nil {
			t.Fatal("Exclude succeeded with a directory at .git/info/exclude")
		}
	})
}

func TestExcludeUsesLinkedWorktreeMetadataAndRefusesSymlinkRedirect(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := committedSetupRepo(t)
	linked := filepath.Join(t.TempDir(), "linked")
	gitIn(t, repo, "worktree", "add", "-q", "-b", "linked", linked)
	if err := ExcludeIfRepository(linked, "/.coop-network-approval"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linked, ".coop-network-approval"), []byte("marker\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	status, err := gitOutputContext(context.Background(), linked, "status", "--porcelain")
	if err != nil || status != "" {
		t.Fatalf("linked worktree marker status = %q, %v", status, err)
	}

	exclude := filepath.Join(repo, ".git", "info", "exclude")
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("unchanged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(exclude); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, exclude); err != nil {
		t.Fatal(err)
	}
	if err := Exclude(repo, "/.another-marker"); err == nil {
		t.Fatal("symlinked info/exclude redirected a host write")
	}
	data, err := os.ReadFile(victim)
	if err != nil || string(data) != "unchanged\n" {
		t.Fatalf("exclude redirect changed victim: %q, %v", data, err)
	}
}

func TestExcludeIfRepositoryRefusesRepositoryControlledGitRedirect(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	victim := committedSetupRepo(t)
	exclude := filepath.Join(victim, ".git", "info", "exclude")
	before, err := os.ReadFile(exclude)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name  string
		plant func(string) error
	}{
		{"symlink", func(path string) error { return os.Symlink(filepath.Join(victim, ".git"), path) }},
		{"gitdir pointer", func(path string) error {
			return os.WriteFile(path, []byte("gitdir: "+filepath.Join(victim, ".git")+"\n"), 0o600)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			project := t.TempDir()
			if err := test.plant(filepath.Join(project, ".git")); err != nil {
				t.Fatal(err)
			}
			if err := ExcludeIfRepository(project, "/.coop-network-approval"); err == nil {
				t.Fatal("repository-controlled .git redirect was accepted")
			}
			after, err := os.ReadFile(exclude)
			if err != nil || string(after) != string(before) {
				t.Fatalf("redirect changed another repository's exclude: %q, %v", after, err)
			}
		})
	}
}

func TestExcludeRejectsGitPointerFIFOsWithoutBlocking(t *testing.T) {
	assertRefusedPromptly := func(t *testing.T, project, fifo string) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- ExcludeIfRepository(project, "/.coop-network-approval") }()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("repository-controlled Git FIFO was accepted")
			}
		case <-time.After(2 * time.Second):
			// Unblock a regressed os.ReadFile so the test process can finish cleanly.
			writer, _ := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
			if writer != nil {
				_ = writer.Close()
			}
			t.Fatal("host Git metadata inspection blocked on a repository-controlled FIFO")
		}
	}

	t.Run("dot git", func(t *testing.T) {
		project := t.TempDir()
		fifo := filepath.Join(project, ".git")
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
		assertRefusedPromptly(t, project, fifo)
	})
	t.Run("common directory", func(t *testing.T) {
		project := committedSetupRepo(t)
		fifo := filepath.Join(project, ".git", "commondir")
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
		assertRefusedPromptly(t, project, fifo)
	})
	t.Run("linked worktree backlink", func(t *testing.T) {
		repo := committedSetupRepo(t)
		project := filepath.Join(t.TempDir(), "linked")
		gitIn(t, repo, "worktree", "add", "-q", "-b", "linked-fifo", project)
		pointer, err := os.ReadFile(filepath.Join(project, ".git"))
		if err != nil {
			t.Fatal(err)
		}
		admin := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(pointer)), "gitdir:"))
		fifo := filepath.Join(admin, "gitdir")
		if err := os.Remove(fifo); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
		assertRefusedPromptly(t, project, fifo)
	})
}

func TestExcludeRejectsGitEntrySymlinkedToDevice(t *testing.T) {
	if _, err := os.Lstat("/dev/null"); err != nil {
		t.Skip("/dev/null is unavailable")
	}
	project := t.TempDir()
	if err := os.Symlink("/dev/null", filepath.Join(project, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := ExcludeIfRepository(project, "/.coop-network-approval"); err == nil {
		t.Fatal("device-backed .git symlink was accepted")
	}
}

// A view is named by its git dir's path, which a new fork of the same name reuses: destroying a
// fork drops its view, so the new fork inherits no rebase the old one left there.
func TestDestroyDropsTheForkGitView(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Cleanup(CloseGitViews)
	repo := committedSetupRepo(t)
	ws, err := Setup(repo, "again")
	if err != nil {
		t.Fatal(err)
	}
	view, _, err := openGitView(t.Context(), ws, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(view.dir, "rebase-merge"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Destroy(repo, "again", pinnedWorkspace(t, repo, "again")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(view.dir); !os.IsNotExist(err) {
		t.Fatalf("the destroyed fork's view is still there: %v", err)
	}
	if ws, err = Setup(repo, "again"); err != nil {
		t.Fatal(err)
	}
	again, _, err := openGitView(t.Context(), ws, nil)
	if err != nil {
		t.Fatal(err)
	}
	if again.operationInFlight() {
		t.Fatal("the new fork inherited the old fork's rebase")
	}
}

// Only a folder that holds nothing but folders is a shell: a file, a link or a named pipe anywhere in
// it, or more folders than a bind mount makes, is a fork's content. Removing a shell removes folders
// only, and leaves the forks folder empty of it.
func TestWorkspaceShellIsOnlyEmptyFolders(t *testing.T) {
	for _, tc := range []struct {
		name  string
		make  func(t *testing.T, ws string)
		shell bool
	}{
		{"empty", func(*testing.T, string) {}, true},
		{"a lone .git", func(t *testing.T, ws string) { mkdirs(t, filepath.Join(ws, ".git", "objects", "pack")) }, true},
		{"a file", func(t *testing.T, ws string) {
			mkdirs(t, filepath.Join(ws, ".git"))
			if err := os.WriteFile(filepath.Join(ws, ".git", "HEAD"), []byte("ref: refs/heads/x\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"a link to a folder", func(t *testing.T, ws string) {
			if err := os.Symlink(t.TempDir(), filepath.Join(ws, ".git")); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"a named pipe", func(t *testing.T, ws string) {
			if err := syscall.Mkfifo(filepath.Join(ws, "pipe"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"too many folders", func(t *testing.T, ws string) {
			for i := range shellFolderLimit {
				mkdirs(t, filepath.Join(ws, "d"+strconv.Itoa(i)))
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := filepath.Join(t.TempDir(), "repo")
			ws := Workspace(repo, "shell")
			mkdirs(t, repo)
			mkdirs(t, ws)
			tc.make(t, ws)
			if got := WorkspaceShell(repo, "shell"); got != tc.shell {
				t.Fatalf("WorkspaceShell = %t, want %t", got, tc.shell)
			}
			if got := WorkspaceGone(repo, "shell"); got != tc.shell {
				t.Fatalf("WorkspaceGone = %t, want %t", got, tc.shell)
			}
			if err := RemoveRemainsLocked(repo, "shell", Identity{}); err != nil {
				t.Fatal(err)
			}
			if pathExists(ws) == tc.shell {
				t.Fatalf("folder kept = %t after RemoveRemainsLocked, want %t", pathExists(ws), !tc.shell)
			}
			if tc.shell && pathExists(Home(repo)) {
				t.Fatal("the empty forks folder stayed")
			}
		})
	}
	if !WorkspaceGone(filepath.Join(t.TempDir(), "repo"), "missing") {
		t.Fatal("a missing folder does not count as gone")
	}
}

func mkdirs(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

// pinnedWorkspace is fork name's workspace as Pin sees it, for a Destroy that deletes it.
func pinnedWorkspace(t *testing.T, repo, name string) os.FileInfo {
	t.Helper()
	info, err := os.Lstat(Workspace(repo, name))
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// Destroy moves only the workspace it was given. One replaced after its pin, by another folder or by
// a link, is refused before anything is deleted, the parent's review branch included, and a link's
// target keeps its files.
func TestDestroyRefusesAWorkspaceReplacedAfterItsPin(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	for _, link := range []bool{false, true} {
		t.Run(map[bool]string{false: "folder", true: "link"}[link], func(t *testing.T) {
			repo := committedSetupRepo(t)
			ws, err := Setup(repo, "swapped")
			if err != nil {
				t.Fatal(err)
			}
			pinned := pinnedWorkspace(t, repo, "swapped")
			gitIn(t, repo, "branch", "review/swapped")
			elsewhere := t.TempDir()
			kept := filepath.Join(elsewhere, "kept.txt")
			if err := os.WriteFile(kept, []byte("kept\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(ws, filepath.Join(t.TempDir(), "moved")); err != nil {
				t.Fatal(err)
			}
			if link {
				err = os.Symlink(elsewhere, ws)
			} else {
				err = os.Mkdir(ws, 0o755)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := Destroy(repo, "swapped", pinned); err == nil {
				t.Fatal("Destroy removed a workspace that was replaced after its pin")
			}
			if _, err := ObserveGit(t.Context(), repo, "rev-parse", "--verify", "refs/heads/review/swapped"); err != nil {
				t.Fatalf("a refused Destroy deleted the review branch: %v", err)
			}
			if _, err := os.Lstat(ws); err != nil {
				t.Fatalf("a refused Destroy removed what is at the fork's name: %v", err)
			}
			if !pathExists(kept) {
				t.Fatal("a refused Destroy deleted a file through a link")
			}
		})
	}
}

// What is made at a fork's name once its workspace moved away goes only if it holds nothing: a link
// goes and what it points at stays, a shell of empty folders goes, and a folder with a file stays,
// with the fork's records, and Destroy names the command that deletes it.
func TestDestroyClearsTheNameOnlyOfWhatHoldsNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(ws, elsewhere string) error
		kept string
	}{
		{"link", func(ws, elsewhere string) error { return os.Symlink(elsewhere, ws) }, ""},
		{"shell", func(ws, _ string) error { return os.MkdirAll(filepath.Join(ws, ".git", "objects"), 0o755) }, ""},
		{"file", func(ws, _ string) error {
			if err := os.MkdirAll(filepath.Join(ws, ".git"), 0o755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(ws, ".git", "index.lock"), nil, 0o644)
		}, filepath.Join(".git", "index.lock")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := filepath.Join(t.TempDir(), "project")
			if err := os.MkdirAll(repo, 0o755); err != nil {
				t.Fatal(err)
			}
			unlock, err := LockState(repo, "gone")
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()
			if err := WriteWorkerContinue(repo, "gone", "coop fork gone --loop -d"); err != nil {
				t.Fatal(err)
			}
			note := filepath.Join(StateDir(repo), "gone.continue")
			elsewhere := t.TempDir()
			outside := filepath.Join(elsewhere, "kept.txt")
			if err := os.WriteFile(outside, []byte("kept\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			ws := Workspace(repo, "gone")
			if err := os.MkdirAll(Home(repo), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := tc.make(ws, elsewhere); err != nil {
				t.Fatal(err)
			}
			err = Destroy(repo, "gone", nil)
			if !pathExists(outside) {
				t.Fatal("Destroy deleted a file through a link at the fork's name")
			}
			if tc.kept != "" {
				if err == nil || !strings.Contains(err.Error(), "coop fork rm gone --force") {
					t.Fatalf("Destroy = %v, want a refusal naming coop fork rm gone --force", err)
				}
				if !pathExists(filepath.Join(ws, tc.kept)) || !pathExists(note) {
					t.Fatal("Destroy deleted files made at the fork's name, or the fork's records")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(ws); !os.IsNotExist(err) {
				t.Fatalf("Destroy left something at the fork's name: %v", err)
			}
			if pathExists(note) {
				t.Fatal("Destroy kept the fork's continue note")
			}
		})
	}
}

// A matching branch name does not mean that a pinned checkout completed.
func TestPinnedSetupRefusesUnfinishedCheckoutOnMatchingBranch(t *testing.T) {
	repo, err := filepath.EvalSymlinks(committedSetupRepo(t))
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSpace(string(readOut(t, repo, "rev-parse", "HEAD")))
	ws := Workspace(repo, "main")
	dir := filepath.Join(ws, ".git")
	v, err := cachedGitView(dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(v.dir, "rebase-merge"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = removeGitView(dir) })
	if err := os.WriteFile(filepath.Join(v.dir, "HEAD"), []byte("ref: refs/heads/main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := SetupPinnedContext(context.Background(), repo, "main", base); err == nil || !strings.Contains(err.Error(), "during a Git operation") {
		t.Fatalf("expected checkout refusal, got %v", err)
	}
	if _, err := os.Stat(ws); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("incomplete workspace remained: %v", err)
	}
}
