package forkctl

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A fork folder from an older format can be a Git worktree of the project on a detached HEAD,
// with no branch named after the fork. Review then has nothing to fetch.
func TestForkReviewNamesTheCauseForAForkWithoutItsBranch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	ws := forkspace.Workspace(repo, "old")
	if err := os.MkdirAll(filepath.Dir(ws), 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "worktree", "add", "--quiet", "--detach", ws)
	if err := os.WriteFile(filepath.Join(ws, "work.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, ws, "add", "-A")
	git(t, ws, "commit", "-qm", "work on a detached HEAD")
	c := &Control{cfg: &config.Config{RepoOverride: repo}, rt: runtime.Runtime{Name: "definitely-not-a-runtime"}}
	out, code, err := reviewCommandOutput(t, c, "old", "--stat")
	var refusal *ui.UsageError
	if !errors.As(err, &refusal) || refusal.Headline != `Fork "old" has no branch named old` ||
		!strings.Contains(refusal.Cause, "older fork format") || !strings.Contains(err.Error(), "switch -c old") || !strings.Contains(err.Error(), "coop fork rm old") {
		t.Fatalf("review = (%d, %v)\n%s\nwant a refusal that names the cause and the next commands", code, err, out)
	}

	// Its suggested repair works: with the branch made, review reads the fork's commit.
	git(t, ws, "switch", "--quiet", "-c", "old")
	out, code, err = reviewCommandOutput(t, c, "old", "--stat")
	if err != nil || code != 0 || !strings.Contains(out, "work.txt") {
		t.Fatalf("review after switch -c = (%d, %v)\n%s", code, err, out)
	}
}

// A fetch that fails for another reason carries Git's own words.
func TestForkFetchKeepsGitsReason(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "perf")
	if err != nil {
		t.Fatal(err)
	}
	git(t, repo, "config", "transfer.unpackLimit", "1")
	if err := os.Chmod(filepath.Join(repo, ".git", "objects"), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(repo, ".git", "objects"), 0o755) })
	if err := os.WriteFile(filepath.Join(ws, "f.txt"), []byte("f\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, ws, "add", "-A")
	git(t, ws, "commit", "-qm", "fork work")
	err = gitFetchInto(repo, ws, "perf")
	if err == nil || !strings.Contains(err.Error(), "exit status") || !strings.Contains(err.Error(), "insufficient permission") {
		t.Fatalf("gitFetchInto = %v, want git's stderr in the error", err)
	}
}
