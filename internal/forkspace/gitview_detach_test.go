package forkspace

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A rebase run under the view puts the view's HEAD on the rebased branch, while the real HEAD still
// says "detached at the base" from before it. Detaching at that same base again right away changes
// nothing in the real HEAD, so the view's newer one used to win and the reset moved the branch to
// the base: a gated review whose rebase conflicted then showed a fork with no changes. The branch
// stays where it was, whether the rebase was aborted or finished.
func TestGitDetachAfterAViewRebaseLeavesTheBranchWhereItWas(t *testing.T) {
	for _, tc := range []struct {
		name     string
		conflict bool
	}{{name: "aborted rebase", conflict: true}, {name: "finished rebase"}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			repo, run := viewTestRepo(t)
			start := strings.TrimSpace(string(readOut(t, repo, "rev-parse", "HEAD")))
			commit := func(file, content, message string) string {
				t.Helper()
				if err := os.WriteFile(filepath.Join(repo, file), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				run("add", file)
				run("commit", "-qm", message)
				return strings.TrimSpace(string(readOut(t, repo, "rev-parse", "HEAD")))
			}
			run("checkout", "-q", "-b", "work")
			tip := commit("tracked.txt", "work\n", "work")
			run("checkout", "-q", "--detach", start)
			base := start
			if tc.conflict {
				base = commit("tracked.txt", "parent\n", "parent")
			}
			if err := GitDetach(ctx, repo, base); err != nil {
				t.Fatal(err)
			}
			if out, err := viewRun(t, repo, "rebase", base, "work"); (err != nil) != tc.conflict {
				t.Fatalf("rebase = %v; want a conflict: %v\n%s", err, tc.conflict, out)
			}
			if tc.conflict {
				if out, err := viewRun(t, repo, "rebase", "--abort"); err != nil {
					t.Fatalf("rebase --abort: %v\n%s", err, out)
				}
			}
			if err := GitDetach(ctx, repo, base); err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(string(readOut(t, repo, "rev-parse", "refs/heads/work"))); got != tip {
				t.Errorf("branch work = %s after the detach; want it left on %s", got, tip)
			}
			if got := strings.TrimSpace(string(readOut(t, repo, "rev-parse", "--abbrev-ref", "HEAD"))); got != "HEAD" {
				t.Errorf("HEAD is on %q after the detach; want it detached", got)
			}
			if got := strings.TrimSpace(string(readOut(t, repo, "rev-parse", "HEAD"))); got != base {
				t.Errorf("HEAD = %s after the detach; want %s", got, base)
			}
			if out, err := viewRun(t, repo, "diff", "--shortstat", "HEAD...work"); err != nil || !strings.Contains(out, "1 file changed") {
				t.Errorf("the branch's own change from the detached HEAD = %q, %v; want one file", out, err)
			}
		})
	}
}
