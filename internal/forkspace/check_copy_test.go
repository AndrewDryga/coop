package forkspace

import (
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
			if err := os.Rename(filepath.Join(repo, ".git"), filepath.Join(repo, "saved")); err != nil {
				t.Fatal(err)
			}
			gitIn(t, dst, "fsck", "--full")
			if GitOut(dst, "rev-parse", "old") != base || GitOut(dst, "symbolic-ref", "HEAD") != "refs/heads/check" || GitOut(dst, "show", ":world") != "world" {
				t.Fatal("missing tag, branch or index object")
			}
			if data, err := os.ReadFile(filepath.Join(dst, ".git", "config")); err != nil || string(data) == "" || strings.Contains(string(data), "unsafe") {
				t.Fatalf("projected config %q %v", data, err)
			}
		})
	}
}
