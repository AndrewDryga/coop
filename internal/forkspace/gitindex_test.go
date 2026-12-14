package forkspace

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// A private index builds a tree without touching what the person has staged, and only the
// commands that build or read a tree run on one.
func TestGitCommandWithIndexLeavesTheRepositorysIndexAlone(t *testing.T) {
	repo, run := gitrepo.New(t)
	if err := os.WriteFile(filepath.Join(repo, "kept.txt"), []byte("kept\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "kept.txt")
	run("commit", "-qm", "Start")
	for name, body := range map[string]string{"staged.txt": "staged\n", "chosen.txt": "chosen\n"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("add", "staged.txt")
	before, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(t.TempDir(), "index")
	private := func(stdin string, args ...string) string {
		t.Helper()
		cmd, err := GitCommandWithIndex(context.Background(), repo, index, args...)
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	private("", "read-tree", "HEAD")
	private("chosen.txt\x00", "update-index", "--add", "-z", "--stdin")
	tree := strings.TrimSpace(private("", "write-tree"))
	if names := GitOut(repo, "ls-tree", "--name-only", tree); names != "chosen.txt\nkept.txt" {
		t.Errorf("the private tree holds %q, want the last commit's file and the chosen one", names)
	}
	if after, _ := os.ReadFile(filepath.Join(repo, ".git", "index")); !bytes.Equal(before, after) {
		t.Error("building a tree in a private index wrote the repository's index")
	}
	if staged := GitOut(repo, "diff", "--cached", "--name-only"); staged != "staged.txt" {
		t.Errorf("staged in the repository's index: %q, want staged.txt alone", staged)
	}
	for _, args := range [][]string{nil, {"commit", "-m", "x"}, {"checkout-index", "--stdin", "-z"}, {"update-ref", "HEAD", tree}, {"-c", "core.hooksPath=x", "write-tree"}} {
		if cmd, err := GitCommandWithIndex(context.Background(), repo, index, args...); err == nil {
			t.Errorf("built %v for %v, want a refusal", cmd.Args, args)
		}
	}
	if _, err := GitCommandWithIndex(context.Background(), repo, "index", "write-tree"); err == nil {
		t.Error("a relative index path was accepted")
	}
}
