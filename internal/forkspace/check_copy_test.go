package forkspace

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCopyCheckGit(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			repo := t.TempDir()
			t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
			gitIn(t, repo, "init", "-q", "--object-format="+format, "-b", "check")
			gitIn(t, repo, "config", "user.name", "Tester")
			gitIn(t, repo, "config", "user.email", "test@example.org")
			base := commitFile(t, repo, "hello", []byte("hello"))
			gitIn(t, repo, "tag", "old")
			head := commitFile(t, repo, "world", []byte("world"))
			if err := os.WriteFile(filepath.Join(repo, "world"), []byte("indexed"), 0600); err != nil {
				t.Fatal(err)
			}
			gitIn(t, repo, "add", "world")
			if err := os.WriteFile(filepath.Join(repo, "world"), []byte("unreferenced"), 0600); err != nil {
				t.Fatal(err)
			}
			unused := strings.TrimSpace(string(readOut(t, repo, "hash-object", "-w", "world")))
			gitIn(t, repo, "update-index", "--split-index")
			gitIn(t, repo, "config", "core.hooksPath", "unsafe")
			gitIn(t, repo, "pack-refs", "--all")
			dst := t.TempDir()
			if err := CopyCheckGit(t.Context(), repo, dst, head, nil); err != nil {
				t.Fatal(err)
			}
			if err := CopyCheckGit(t.Context(), repo, t.TempDir(), base, nil); err == nil {
				t.Fatal("accepted changed head")
			}
			if err := SeedWorkingGit(t.Context(), repo, dst, head, nil); err != nil {
				t.Fatal(err)
			}
			gitIn(t, dst, "rev-parse", "--verify", "HEAD@{0}^{commit}")
			log, err := os.ReadFile(filepath.Join(dst, ".git", "logs", "HEAD"))
			if err != nil || strings.Count(string(log), "\n") != 1 || !strings.HasPrefix(string(log), strings.Repeat("0", len(head))+" "+head+" ") {
				t.Fatalf("unexpected private history: %s", log)
			}
			if err := os.Rename(filepath.Join(repo, ".git"), filepath.Join(repo, "saved")); err != nil {
				t.Fatal(err)
			}
			gitIn(t, dst, "fsck", "--full")
			if GitOut(dst, "cat-file", "-t", unused) != "" {
				t.Fatal("exported an unreachable loose object")
			}
			if GitOut(dst, "rev-parse", "old") != base || GitOut(dst, "symbolic-ref", "HEAD") != "refs/heads/check" || GitOut(dst, "show", ":world") != "indexed" {
				t.Fatal("missing tag, branch or index object")
			}
			if data, err := os.ReadFile(filepath.Join(dst, ".git", "config")); err != nil || string(data) == "" || strings.Contains(string(data), "unsafe") {
				t.Fatalf("projected config %q %v", data, err)
			}
		})
	}
}

func TestServiceGitSnapshot(t *testing.T) {
	for _, first := range []bool{true, false} {
		repo := t.TempDir()
		t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
		gitIn(t, repo, "init", "-q", "-b", "box")
		if !first {
			gitIn(t, repo, "config", "user.name", "Tester")
			gitIn(t, repo, "config", "user.email", "test@example.org")
			commitFile(t, repo, "hello", []byte("hello"))
		}
		before, err := SnapshotServiceGit(t.Context(), repo)
		if err != nil {
			t.Fatal(err)
		}
		defer before.Close()
		if err := os.WriteFile(filepath.Join(repo, "file"), []byte("one"), 0600); err != nil {
			t.Fatal(err)
		}
		gitIn(t, repo, "add", "file")
		gitIn(t, repo, "update-index", "--split-index")
		after, err := SnapshotServiceGit(t.Context(), repo)
		if err != nil {
			t.Fatal(err)
		}
		defer after.Close()
		if after.Fingerprint == before.Fingerprint {
			t.Fatal("missed a new staged file")
		}
		for _, snapshot := range []*ServiceGitSnapshot{before, after} {
			dst := t.TempDir()
			if err := snapshot.CopyTo(t.Context(), dst); err != nil {
				t.Fatal(err)
			}
			if GitOut(dst, "symbolic-ref", "HEAD") != "refs/heads/box" || (GitOut(dst, "show", ":file") == "one") != (snapshot == after) {
				t.Fatal("did not preserve snapshot")
			}
		}
	}
}

func TestServiceGitSubmodule(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	repo, lib := t.TempDir(), t.TempDir()
	for _, dir := range []string{repo, lib} {
		gitIn(t, dir, "init", "-q", "-b", "main")
		gitIn(t, dir, "config", "user.name", "Tester")
		gitIn(t, dir, "config", "user.email", "test@example.org")
		commitFile(t, dir, "file", []byte("hello"))
	}
	gitIn(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", "--name", "one", lib, "vendor/lib")
	gitIn(t, repo, "commit", "-qm", "library")
	// A second gitlink with no working directory is uninitialized.
	gitIn(t, repo, "update-index", "--add", "--cacheinfo", "160000", strings.TrimSpace(string(readOut(t, lib, "rev-parse", "HEAD"))), "later")
	s, err := SnapshotServiceGit(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dst := t.TempDir()
	if err := s.CopyTo(t.Context(), dst); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(filepath.Join(dst, "vendor"), os.DirFS(filepath.Join(repo, "vendor"))); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(repo, ".git"), filepath.Join(repo, "saved")); err != nil {
		t.Fatal(err)
	}
	module := filepath.Join(dst, "vendor/lib")
	gitIn(t, module, "fsck", "--full")
	if actual := string(readOut(t, module, "show", "HEAD:file")); actual != "hello" {
		t.Fatal("module lost its store", actual)
	}
	if actual := string(readOut(t, module, "status", "--porcelain")); actual != "" {
		t.Fatal("module worktree changed", actual)
	}
	if _, err := GitOutErr(module, "rev-parse", "HEAD"); err != nil {
		t.Error(err)
	}
}

// The copy has just been confirmed on its revision, so seeding it does not ask git again. A branch
// with no commit gets no history.
func TestSeedWorkingGitUsesTheConfirmedRevision(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, key := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(key, "test@example.com")
	}
	repo := t.TempDir()
	gitIn(t, repo, "init", "-q")
	_, empty, err := UnbornBranch(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	fresh := t.TempDir()
	if err := errors.Join(CopyCheckGit(t.Context(), repo, fresh, empty, nil), SeedWorkingGit(t.Context(), repo, fresh, empty, nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(fresh, ".git", "logs")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a branch with no commit has a history: %v", err)
	}
	head := commitFile(t, repo, "a", []byte("a"))
	dst := t.TempDir()
	runs := gitRuns(t)
	if err := errors.Join(CopyCheckGit(t.Context(), repo, dst, head, nil), SeedWorkingGit(t.Context(), repo, dst, head, nil)); err != nil {
		t.Fatal(err)
	}
	if n := runs(" rev-parse "); n != 1 {
		t.Fatalf("copying and seeding resolved the revision %d times, want once", n)
	}
}
