package forkctl

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

func TestRecoverPrivateRebase(t *testing.T) {
	for _, test := range []string{"before checkout", "after checkout", "after ref", "branch switched", "host stage", "parent moved", "rollback", "other controller"} {
		t.Run(test, func(t *testing.T) {
			repo, ws, id, c := reviewedForkForGate(t, "recover")
			request := mergeConflictRecorded(t, c, repo, id)
			candidate, current, err := tasks.ReadForkCandidate(repo, id)
			if err != nil || !current {
				t.Fatalf("candidate: %v", err)
			}
			if err := forkspace.GitFetchPinnedContext(t.Context(), repo, ws, request.Onto); err != nil {
				t.Fatal(err)
			}
			original, err := inspectRebase(ws, candidate.Head)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(ws, "feature.txt")
			if err := os.WriteFile(file, []byte("resolved\n"), 0644); err != nil {
				t.Fatal(err)
			}
			git(t, ws, "add", "feature.txt")
			tree := forkspace.GitOut(ws, "write-tree")
			head := forkspace.GitOut(ws, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit-tree", tree, "-p", request.Onto, "-m", "resolved")
			if !forkspace.ValidObjectID(head) {
				t.Fatal("missing resolution")
			}
			git(t, ws, "restore", "--staged", "--worktree", "--", "feature.txt")
			i := rebaseInstall{
				Version: 1, Fork: id, Candidate: candidate.ID, CandidateHead: candidate.Head, CandidateTree: candidate.Tree,
				Requested: request.RequestedAt(), Branch: request.Branch, Onto: request.Onto, Cause: request.Cause,
				Head: head, Tree: tree, Original: original, Phase: "prepared", Request: "00000000000000000000000000000000",
			}
			controller, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{
				Kind: forkspace.ExecutionForkLoop, Role: forkspace.ExecutionRoleController, Workspace: ws, Fork: &id, SourceID: "loop-test",
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := forkspace.EndExecution(repo, controller); err != nil {
					t.Error(err)
				}
			}()
			want, accept := original.Head, false
			switch test {
			case "before checkout":
				want, accept = head, true
			case "after checkout", "after ref":
				if err := forkspace.CheckoutIsolatedTree(t.Context(), ws, original.Head, head); err != nil {
					t.Fatal(err)
				}
				if test == "after ref" {
					git(t, ws, "update-ref", original.Target, head, original.Head)
					i.Phase = "moving"
				}
				commitInParent(t, repo, "later", "independent\n")
				want, accept = head, true
			case "parent moved":
				commitInParent(t, repo, "later", "independent\n")
			case "rollback":
				i.Phase = "moving"
			case "host stage":
				if err := os.WriteFile(file, []byte("manual\n"), 0644); err != nil {
					t.Fatal(err)
				}
				git(t, ws, "add", "feature.txt")
			case "branch switched":
				git(t, ws, "switch", "-qc", "outside")
			}
			path := forkspace.RebaseInstallPath(repo, id)
			if err := writeIsolatedRecord(repo, path, i); err != nil {
				t.Fatal(err)
			}
			if _, err := ForkHasPendingLand(repo, id); err == nil {
				t.Fatal("an interrupted installation did not block disposal")
			}
			owner := controller
			if test == "other controller" {
				owner.Token = "other"
			}
			err = c.RecoverRebase(repo, id, owner)
			if (err == nil) != accept {
				t.Fatalf("accepted=%v, want %v: %v", err == nil, accept, err)
			}
			if got := forkspace.GitOut(ws, "rev-parse", original.Target); got != want {
				t.Fatalf("branch %s, want %s", got, want)
			}
			if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) != (accept || test == "parent moved") {
				t.Fatalf("unexpected journal lifetime: %v", err)
			}
			if test == "host stage" && forkspace.GitOut(ws, "show", ":feature.txt") != "manual" {
				t.Fatal("lost outside staging")
			}
			if accept {
				if err := c.RecoverRebase(repo, id, owner); err != nil {
					t.Fatalf("repeat recovery: %v", err)
				}
			}
		})
	}
}
