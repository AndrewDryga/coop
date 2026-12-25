package forkspace

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func fsckRun(t *testing.T, repo string) (string, error) {
	t.Helper()
	var output bytes.Buffer
	err := RunGitFsck(context.Background(), repo, os.Environ(), &output, &output,
		"--full", "--strict", "--no-dangling", "--no-progress")
	return output.String(), err
}

func TestGitFsckHealthyMetadata(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			t.Setenv("GIT_DEFAULT_HASH", format)
			repo, run := viewTestRepo(t)
			t.Setenv(GitViewRootEnv, t.TempDir())
			check := func(path string) {
				t.Helper()
				if out, err := fsckRun(t, path); err != nil {
					t.Fatalf("fsck: %v\n%s", err, out)
				}
				if entries, err := os.ReadDir(os.Getenv(GitViewRootEnv)); err != nil || len(entries) != 0 {
					t.Fatalf("fsck left temporary metadata: %v, %v", entries, err)
				}
			}
			check(repo)
			run("pack-refs", "--all")
			check(repo)
			linked := filepath.Join(t.TempDir(), "linked")
			run("worktree", "add", "-q", linked, "-b", "linked")
			check(linked)
			if err := os.WriteFile(filepath.Join(repo, ".git", "shallow"), readOut(t, repo, "rev-parse", "HEAD"), 0o600); err != nil {
				t.Fatal(err)
			}
			check(repo)
			view, err := fsckGitView(context.Background(), repo)
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(view.dir)
			if info, err := os.Lstat(filepath.Join(view.dir, "refs")); err != nil || !info.IsDir() {
				t.Fatalf("fsck refs root is not a real directory: %v, %v", info, err)
			}
		})
	}
}

func TestGitFsckRejectsInvalidHistory(t *testing.T) {
	for _, damage := range []string{"missing-object", "malformed-ref", "ignored-fsck-error"} {
		t.Run(damage, func(t *testing.T) {
			repo, run := viewTestRepo(t)
			t.Setenv(GitViewRootEnv, t.TempDir())
			switch damage {
			case "missing-object":
				blob := strings.TrimSpace(string(readOut(t, repo, "rev-parse", "HEAD:tracked.txt")))
				if err := os.Remove(filepath.Join(repo, ".git", "objects", blob[:2], blob[2:])); err != nil {
					t.Fatal(err)
				}
			case "malformed-ref":
				if err := os.WriteFile(filepath.Join(repo, ".git", "refs", "heads", "invalid"), []byte("not-an-object\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "ignored-fsck-error":
				tree := strings.TrimSpace(string(readOut(t, repo, "rev-parse", "HEAD^{tree}")))
				cmd := exec.Command("git", "-C", repo, "hash-object", "-t", "commit", "--literally", "-w", "--stdin")
				cmd.Stdin = strings.NewReader("tree " + tree + "\ncommitter T <t@t> 0 +0000\n\nmissing author\n")
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("fixture commit: %v: %s", err, out)
				}
				commit := strings.TrimSpace(string(out))
				run("update-ref", "refs/heads/invalid", commit)
				run("config", "fsck.missingAuthor", "ignore")
				run("fsck", "--full", "--strict", "--no-reflogs", "--no-dangling")
			}
			if out, err := fsckRun(t, repo); err == nil {
				t.Fatalf("fsck accepted %s: %s", damage, out)
			}
			if entries, err := os.ReadDir(os.Getenv(GitViewRootEnv)); err != nil || len(entries) != 0 {
				t.Fatalf("rejected history left metadata: %v, %v", entries, err)
			}
		})
	}
}

// The snapshot copies HEAD, the refs, packed-refs, shallow and the config by content. A link, a
// FIFO, a device or a file past its limit is refused at once, and the snapshot is removed.
func TestGitFsckRejectsUnsafeMetadataAndCleansUp(t *testing.T) {
	for _, file := range []struct {
		name  string
		limit int64 // 0: a folder, which has no size limit
	}{
		{"HEAD", gitPointerLimit}, {"config", gitConfigLimit}, {"refs", 0}, {"refs/heads/main", gitPointerLimit},
		{"packed-refs", gitStoreFileLimit}, {"shallow", gitStoreFileLimit},
	} {
		for _, kind := range []string{"symlink", "fifo", "device", "oversize"} {
			if kind == "oversize" && file.limit == 0 {
				continue
			}
			t.Run(file.name+"/"+kind, func(t *testing.T) {
				repo, _ := viewTestRepo(t)
				t.Setenv(GitViewRootEnv, t.TempDir())
				path := filepath.Join(repo, ".git", file.name)
				if kind == "symlink" {
					if err := os.RemoveAll(path); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink("/nonexistent-outside-repository", path); err != nil {
						t.Fatal(err)
					}
				} else {
					plantMetadata(t, path, kind, file.limit)
				}
				err := returnsWithin(t, "fsck with "+kind+" "+file.name, func() error {
					return RunGitFsck(context.Background(), repo, os.Environ(), nil, nil)
				})
				if err == nil {
					t.Fatalf("fsck accepted %s %s", kind, file.name)
				}
				if kind == "oversize" && !strings.Contains(err.Error(), "more than the") {
					t.Fatalf("oversize %s = %v; want it refused for its size before any copy", file.name, err)
				}
				if entries, err := os.ReadDir(os.Getenv(GitViewRootEnv)); err != nil || len(entries) != 0 {
					t.Fatalf("failed fsck left metadata: %v, %v", entries, err)
				}
			})
		}
	}
}

func TestGitSnapshotUsesProtectedViewRoot(t *testing.T) {
	repo, run := viewTestRepo(t)
	run("config", "core.hooksPath", "tools/hooks")
	root := t.TempDir()
	t.Setenv(GitViewRootEnv, root)
	t.Setenv("TMPDIR", repo)
	view, err := fsckGitView(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(view.dir)
	if !sameFile(filepath.Dir(view.dir), root) {
		t.Fatalf("snapshot made outside host Git views: %q", view.dir)
	}
	if mode, err := os.Stat(view.dir); err != nil || mode.Mode().Perm()&0077 != 0 {
		t.Fatalf("snapshot permissions: %v %v", mode, err)
	}
	if err := os.RemoveAll(view.dir); err != nil {
		t.Fatal(err)
	}

	// A missing temporary directory must not disable hook discovery.
	t.Setenv("TMPDIR", filepath.Join(repo, "absent"))
	if got := HooksFolder(repo); got != "tools/hooks" {
		t.Fatalf("configured hook folder: %q", got)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("left Git inputs: %v, %v", entries, err)
	}

	t.Setenv(GitViewRootEnv, filepath.Join(repo, "views"))
	if _, err := fsckGitView(t.Context(), repo); err == nil {
		t.Fatal("accepted snapshot inside working tree")
	}
}

func TestGitSnapshotLinkedConfiguration(t *testing.T) {
	repo, git := viewTestRepo(t)
	git("config", "user.name", "PrivateName")
	git("remote", "add", "local", "/private-repo")
	config := filepath.Join(repo, ".git/config")
	at := filepath.Join(repo, "project.conf")
	if err := os.Rename(config, at); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../project.conf", config); err != nil {
		t.Fatal(err)
	}
	view, err := fsckGitView(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(view.dir)
	body, err := os.ReadFile(filepath.Join(view.dir, "config"))
	if err != nil || bytes.Contains(body, []byte("PrivateName")) || bytes.Contains(body, []byte("private-repo")) {
		t.Fatal("exported values without a visibility check")
	}
	if err := os.Link(at, filepath.Join(repo, "alias")); err != nil {
		t.Fatal(err)
	}
	if v, err := fsckGitView(t.Context(), repo); err == nil {
		os.RemoveAll(v.dir)
		t.Fatal("accepted aliased config")
	}
}
