package tasks

import (
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
)

// Any coop task command frees the tasks of a session that ended, and the same editor started again
// takes them back while nobody else did.
func TestTaskCommandsReleaseEndedClaims(t *testing.T) {
	repo := initRepo(t)
	root := repo + "/" + TasksRoot
	old, stop := sleeperActor(t, "codex")
	other, _ := sleeperActor(t, "claude")
	me := selfActor(t, "codex")
	ids := []string{"back", "leased-later", "taken"}
	sessionClaims(t, root, old, ids...)
	sessionClaims(t, root, other, "live")
	if _, err := tasksFolderMoveWith(root, []string{mustPersonTask(t, root)}, StateInProgress, "claim", claimOptions{}); err != nil {
		t.Fatal(err)
	}
	list := func() string {
		t.Helper()
		return captureStdout(t, func() {
			if code, err := CmdTasks(Host{}, &config.Config{RepoOverride: repo}, nil); code != 0 || err != nil {
				t.Errorf("coop tasks = %d, %v", code, err)
			}
		})
	}
	list()
	for _, id := range ids {
		if _, owned := taskOwned(t, root, id); !owned {
			t.Fatalf("%s lost the claim of a running session", id)
		}
	}
	stop()
	if out := list(); strings.Contains(out, "stopped") {
		t.Fatalf("the claims stayed:\n%s", out)
	}
	list() // a second read finds nothing more to do
	for _, id := range ids {
		if _, owned := taskOwned(t, root, id); owned || mustTask(t, root, id).State != StateInProgress {
			t.Fatalf("%s was not freed", id)
		}
		if log := taskLogOf(t, root, id); strings.Count(log, endedClaimReleased) != 1 {
			t.Fatalf("%s: log %q", id, log)
		}
	}
	for _, id := range []string{"live", "person"} {
		if _, owned := taskOwned(t, root, id); !owned {
			t.Fatalf("%s lost its claim", id)
		}
	}
	if _, err := ClaimSessionTask(root, mustTask(t, root, "taken"), other); err != nil {
		t.Fatal(err)
	}
	lease, _, err := TryTaskLease(root, mustTask(t, root, "leased-later"), testLeaseOwner())
	if err != nil || lease == nil {
		t.Fatalf("lease: %v", err)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	adopted, leased, err := AdoptSessionClaims(root, []string{root}, old, me)
	if err != nil || len(leased) != 0 || len(adopted) != 1 || adopted[0] != "back" {
		t.Fatalf("adoption = %v, %v, %v; want [back]", adopted, leased, err)
	}
	if now, owned := taskOwned(t, root, "back"); !owned || now.ActorPID != me.PID || now.Released {
		t.Fatalf("claim = %+v, %t", now, owned)
	}
	if now, _ := taskOwned(t, root, "taken"); now.ActorPID != other.PID {
		t.Fatalf("claim = %+v", now)
	}
}

// A pre-flight's release is final, also of a claim a read let go before.
func TestPreflightForgetsAnEndedClaim(t *testing.T) {
	repo := initRepo(t)
	root := repo + "/" + TasksRoot
	old, stop := sleeperActor(t, "codex")
	sessionClaims(t, root, old, "one")
	stop()
	if ids := ReleaseEndedClaims(t.Context(), repo, []string{root}); len(ids) != 1 {
		t.Fatalf("released %v", ids)
	}
	if _, err := ReleaseGoneOwners(t.Context(), repo, []string{root}); err != nil {
		t.Fatal(err)
	}
	if ids, _, err := AdoptSessionClaims(root, []string{root}, old, selfActor(t, "codex")); err != nil || len(ids) != 0 {
		t.Fatalf("adoption = %v, %v", ids, err)
	}
}

// The list still says that a freed task's commit is in the project.
func TestAnEndedClaimKeepsTheCloseCommand(t *testing.T) {
	repo := initRepo(t)
	root := repo + "/" + TasksRoot
	old, stop := sleeperActor(t, "codex")
	sessionClaims(t, root, old, "one", "two")
	commitConcurrentHostTask(t, repo, "one")
	stop()
	ReleaseEndedClaims(t.Context(), repo, []string{root})
	t.Chdir(repo)
	if out := listing(t, root); strings.Count(out, "Work is committed · close it: ") != 1 || !strings.Contains(out, "coop tasks done one") {
		t.Fatalf("listing:\n%s", out)
	}
}

func mustPersonTask(t *testing.T, root string) string {
	t.Helper()
	return taskWithCompletedChecklist(t, root, StateTodo, "person").ID
}
