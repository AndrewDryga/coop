package forkspace

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// A filesystem without a rename that refuses to replace (NFS, SMB, exFAT) answers EINVAL, ENOTSUP or
// ENOSYS, and staging moves the workspace with a plain rename there. Any other failure keeps it.
func TestStageWorkspaceDiscardRenamesPlainlyWhereNoReplaceIsMissing(t *testing.T) {
	original := renameNoReplace
	t.Cleanup(func() { renameNoReplace = original })
	for _, tc := range []struct {
		err    error
		staged bool
	}{{unix.EINVAL, true}, {unix.ENOTSUP, true}, {unix.ENOSYS, true}, {unix.EXDEV, false}} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			renameNoReplace = func(int, string, int, string) error { return tc.err }
			repo, workspace := stagedFixture(t, "session-1")
			handle, info, err := Pin(workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer handle.Close()
			staged, err := StageWorkspaceDiscardLocked(repo, "session-1", info)
			if !tc.staged {
				if !errors.Is(err, tc.err) || !pathExists(filepath.Join(workspace, "payload.bin")) {
					t.Fatalf("stage = %q, %v; want %v and the workspace kept", staged, err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(workspace); !os.IsNotExist(err) {
				t.Fatalf("the fork path still exists after staging: %v", err)
			}
			if !pathExists(filepath.Join(staged, "payload.bin")) {
				t.Fatal("staging lost the workspace's files")
			}
		})
	}
}

func stagedFixture(t *testing.T, name string) (string, string) {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "project")
	workspace := Workspace(repo, name)
	writeBytes(t, filepath.Join(workspace, "payload.bin"), 128<<10)
	return repo, workspace
}

// A half-deleted directory is one no later pass can identify: its .git is already gone, so planning
// refuses it and the bytes stay forever. Renaming the exact pinned inode into coop's own control
// directory FIRST makes the remains of a removal that dies halfway unambiguous garbage, and makes
// finishing the delete a directory listing instead of a judgement.
func TestStageWorkspaceDiscardMovesTheExactInodeOutOfTheForkRoot(t *testing.T) {
	repo, workspace := stagedFixture(t, "session-1")
	handle, info, err := Pin(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()

	staged, err := StageWorkspaceDiscardLocked(repo, "session-1", info)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(workspace); !os.IsNotExist(err) {
		t.Fatalf("the fork path still exists after staging: %v", err)
	}
	if !strings.HasPrefix(staged, StagedDiscardDir(repo)+string(filepath.Separator)) {
		t.Fatalf("staged path %q is not inside the control directory %q", staged, StagedDiscardDir(repo))
	}
	if _, err := os.Lstat(filepath.Join(staged, "payload.bin")); err != nil {
		t.Fatalf("staging lost the bytes it was supposed to keep until purge: %v", err)
	}
	pending, err := StagedDiscards(repo, "session-1")
	if err != nil || len(pending) != 1 || pending[0] != staged {
		t.Fatalf("StagedDiscards = %v, %v, want [%s]", pending, err, staged)
	}
}

// The receipt is the absence of the bytes, not the return of RemoveAll.
func TestPurgeStagedDiscardsIsIdempotentAndScopedToItsFork(t *testing.T) {
	repo, workspace := stagedFixture(t, "session-1")
	handle, info, err := Pin(workspace)
	if err != nil {
		t.Fatal(err)
	}
	stagedOne, err := StageWorkspaceDiscardLocked(repo, "session-1", info)
	_ = handle.Close()
	if err != nil {
		t.Fatal(err)
	}
	otherWorkspace := Workspace(repo, "session-2")
	writeBytes(t, filepath.Join(otherWorkspace, "payload.bin"), 128<<10)
	otherHandle, otherInfo, err := Pin(otherWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	stagedTwo, err := StageWorkspaceDiscardLocked(repo, "session-2", otherInfo)
	_ = otherHandle.Close()
	if err != nil {
		t.Fatal(err)
	}

	removed, err := PurgeStagedDiscards(repo, "session-1")
	if err != nil || removed != 1 {
		t.Fatalf("PurgeStagedDiscards(session-1) = %d, %v, want 1, nil", removed, err)
	}
	if _, err := os.Lstat(stagedOne); !os.IsNotExist(err) {
		t.Fatalf("purged staging still exists: %v", err)
	}
	if _, err := os.Lstat(stagedTwo); err != nil {
		t.Fatalf("purging one fork removed another fork's staged bytes: %v", err)
	}
	if removed, err := PurgeStagedDiscards(repo, "session-1"); err != nil || removed != 0 {
		t.Fatalf("replayed purge = %d, %v, want 0, nil", removed, err)
	}
	if removed, err := PurgeStagedDiscards(repo, ""); err != nil || removed != 1 {
		t.Fatalf("PurgeStagedDiscards(all) = %d, %v, want 1, nil", removed, err)
	}
	if pending, err := StagedDiscards(repo, ""); err != nil || len(pending) != 0 {
		t.Fatalf("StagedDiscards after purging everything = %v, %v", pending, err)
	}
}

// A delete interrupted after the rename but before the tree was gone must finish on the next pass
// without needing anything the crash took with it.
func TestPurgeStagedDiscardsResumesAPartiallyRemovedTree(t *testing.T) {
	repo, workspace := stagedFixture(t, "session-1")
	writeBytes(t, filepath.Join(workspace, "deep", "nested.bin"), 64<<10)
	handle, info, err := Pin(workspace)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := StageWorkspaceDiscardLocked(repo, "session-1", info)
	_ = handle.Close()
	if err != nil {
		t.Fatal(err)
	}
	// The crash: one file removed, the rest of the tree still on disk.
	if err := os.Remove(filepath.Join(staged, "payload.bin")); err != nil {
		t.Fatal(err)
	}

	removed, err := PurgeStagedDiscards(repo, "")
	if err != nil || removed != 1 {
		t.Fatalf("resumed purge = %d, %v, want 1, nil", removed, err)
	}
	if _, err := os.Lstat(staged); !os.IsNotExist(err) {
		t.Fatalf("resumed purge left the tree behind: %v", err)
	}
}

// Staging is a destructive move, so it fences on the same proof discard does: the pinned inode.
func TestStageWorkspaceDiscardRefusesAReusedPathAndAMissingOne(t *testing.T) {
	repo, workspace := stagedFixture(t, "session-1")
	handle, info, err := Pin(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	if err := os.RemoveAll(workspace); err != nil {
		t.Fatal(err)
	}
	writeBytes(t, filepath.Join(workspace, "replacement.bin"), 16<<10)

	if _, err := StageWorkspaceDiscardLocked(repo, "session-1", info); err == nil {
		t.Fatal("staging accepted a workspace that was replaced under the same path")
	}
	if _, err := os.Lstat(filepath.Join(workspace, "replacement.bin")); err != nil {
		t.Fatalf("a refused staging moved the replacement anyway: %v", err)
	}
	if _, err := StageWorkspaceDiscardLocked(repo, "absent", info); err == nil {
		t.Fatal("staging accepted a missing workspace")
	}
	if _, err := StageWorkspaceDiscardLocked(repo, "bad..name", info); err == nil {
		t.Fatal("staging accepted an invalid fork name")
	}
}

// Anything inside the private control directory is coop's own garbage, but a hand-made entry that
// does not carry the staging shape is still somebody's data: report it, never delete it.
func TestStagedDiscardsRefusesToClaimForeignControlEntries(t *testing.T) {
	repo, workspace := stagedFixture(t, "session-1")
	handle, info, err := Pin(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StageWorkspaceDiscardLocked(repo, "session-1", info); err != nil {
		t.Fatal(err)
	}
	_ = handle.Close()
	foreign := filepath.Join(StagedDiscardDir(repo), "operator-copy")
	writeBytes(t, filepath.Join(foreign, "keep.bin"), 8<<10)

	removed, err := PurgeStagedDiscards(repo, "")
	if err != nil || removed != 1 {
		t.Fatalf("purge = %d, %v, want only the staged fork removed", removed, err)
	}
	if _, err := os.Lstat(filepath.Join(foreign, "keep.bin")); err != nil {
		t.Fatalf("purge deleted an entry it could not prove it owned: %v", err)
	}
}

// The staging folder sits in the forks folder, which a box can write. With .discarding replaced by
// a link to a folder elsewhere, staging refuses, and the workspace neither moves there nor leaves
// the forks tree.
func TestStageWorkspaceDiscardNeverMovesThroughALink(t *testing.T) {
	repo, ws := stagedFixture(t, "session-1")
	handle, info, err := Pin(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	outside := t.TempDir()
	if err := os.Symlink(outside, StagedDiscardDir(repo)); err != nil {
		t.Fatal(err)
	}
	if _, err := StageWorkspaceDiscardLocked(repo, "session-1", info); err == nil {
		t.Fatal("staging moved the workspace through a .discarding link")
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("the workspace went where the link points: %v, %v", entries, err)
	}
	if !SamePinned(ws, info) {
		t.Fatal("the refused staging moved the workspace")
	}
}

// A swap that comes after the staging folder is opened changes nothing either: the workspace moves
// into the folder staging opened, by its descriptor, never where the new link points.
func TestStageWorkspaceDiscardKeepsToTheFolderItOpened(t *testing.T) {
	repo, ws := stagedFixture(t, "session-1")
	handle, info, err := Pin(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	if err := os.MkdirAll(StagedDiscardDir(repo), 0o700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	swapped := swapAtCheck(t, Home(repo), 1, StagedDiscardDir(repo), outside)
	_, _ = StageWorkspaceDiscardLocked(repo, "session-1", info)
	if !*swapped {
		t.Fatal("the swap never happened")
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("the workspace went where the link points: %v, %v", entries, err)
	}
	entries, err := os.ReadDir(StagedDiscardDir(repo) + ".pinned")
	if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "session-1.") {
		t.Fatalf("the workspace is not in the folder staging opened: %v, %v", entries, err)
	}
}

// The workers delete folders side by side and never leave the tree, whatever its links point at.
func TestRemoveStagedDiscardStaysInsideItsTree(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(filepath.Join(outside, "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(outside, "deep", "kept.txt")
	if err := os.WriteFile(kept, []byte("kept\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(t.TempDir(), "staged")
	for _, dir := range []string{"a/b/c/d/e/f", "a/x", "g", "h/i"} {
		dir = filepath.Join(staged, dir)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "file.txt"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
			t.Fatal(err)
		}
	}
	if err := removeStagedDiscard(staged); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the staged tree stays: %v", err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("a file outside the tree is gone: %v", err)
	}
}
