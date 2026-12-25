package cli

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkctl"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/tasks"
)

func TestForkPrivateReviewInstall(t *testing.T) {
	for _, kind := range []string{"ordinary", "yes", "no", "changed assignment", "outside save"} {
		t.Run(kind, func(t *testing.T) {
			const id = "2026-11-06-fork-private-review"
			repo := initRepo(t)
			seedForkDecisionTask(t, repo, id)
			commitForkNetworkPreflightFixture(t, repo)
			a := forkNetworkPreflightApp(t, repo)
			ws, fork := setUpForkForDecision(t, repo, "writer")
			var ran []string
			reviews := 0
			work := completingForkPass(t, &ran, &reviews)
			var before, head, queue string
			var plan tasks.PendingReviewPlan
			resumed := false
			stop := errors.New("stopped before verdict")
			a.forkLoopRun = func(spec loop.RunSpec) (int, error) {
				if spec.CandidateReview != nil {
					t.Fatal("review bypassed")
				}
				if spec.PublishReview == nil {
					t.Fatal("no controller")
				}
				if before != "" {
					resumed = true
					pending, err := tasks.LoadPendingReviewCohort(ws, []string{queue}, plan)
					if err != nil || len(pending.Subjects) != 1 || pending.Subjects[0].EndHead != head {
						t.Fatalf("no pending signoff for update: %v %v", pending.IDs(), err)
					}
					return 1, stop
				}
				queue = filepath.Join(ws, spec.Queues[0])
				base := forkspace.GitOut(ws, "rev-parse", "HEAD")
				var err error
				plan, err = tasks.NewPendingReviewPlan(ws, []string{queue}, base, "fixture", "coop fork writer", tasks.PendingReviewStage{Targets: []string{"model"}, Prompt: "review", Writes: "repo"}, 5, false, tasks.PendingReviewStage{}, false)
				if err != nil {
					t.Fatal(err)
				}
				task, ok, err := tasks.CurrentTask(queue, id)
				if err != nil || !ok {
					t.Fatal(err)
				}
				lease, _, err := tasks.TryTaskLease(queue, task, testLeaseOwner())
				if err != nil || lease == nil {
					t.Fatal(err)
				}
				if code, err := work(spec); code != 0 || err != nil {
					t.Fatalf("work: %d %v", code, err)
				}
				done, ok, err := tasks.CurrentTask(queue, id)
				if err != nil || !ok {
					t.Fatal(err)
				}
				if err := tasks.FinalizeQueuedCompletion(tasks.QueuedTask{Root: queue, Item: done}); err != nil {
					t.Fatal(err)
				}
				if err := lease.MarkCompletedForReview(ws, done, plan, false); err != nil {
					t.Fatal(err)
				}
				if err := lease.Release(); err != nil {
					t.Fatal(err)
				}
				before = forkspace.GitOut(ws, "rev-parse", "HEAD")
				g, attempt, err := box.NewForkReviewCheckout(a.cfg, box.RunSpec{Ctx: t.Context(), Repo: ws, ActivityRepo: repo, ActivityKind: forkspace.ExecutionForkLoop, ForkName: fork.Name, ForkGeneration: string(fork.Generation), ForkOwner: spec.ForkOwner, Batch: true, LoopQueues: []string{queue}, RepoReadOnlyPaths: []string{queue}}, before)
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := g.Close(); err != nil {
						t.Error(err)
					}
				}()
				dir := attempt.Repo
				git(t, dir, "config", "user.name", "Reviewer")
				git(t, dir, "config", "user.email", "review@example.org")
				git(t, dir, "config", "box.private", "yes")
				put := func(name, body string) {
					path := filepath.Join(dir, name)
					if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte(body), 0644); err != nil {
						t.Fatal(err)
					}
					git(t, dir, "add", "-f", "--", name)
				}
				put("review.txt", "reviewed\n")
				if kind != "ordinary" {
					put(".claude/settings.json", "{}\n")
				}
				git(t, dir, "commit", "-qm", "reviewed")
				head = forkspace.GitOut(dir, "rev-parse", "HEAD")
				if err := g.Validate(); err != nil {
					t.Fatal(err)
				}
				update, err := tasks.RequireForkReview(repo, fork, spec.ActivityTask.Assignment, plan)
				if err != nil {
					t.Fatal(err)
				}
				if err := spec.PublishReview(t.Context(), update, plan, before, dir, head); err != nil {
					return 1, err
				}
				return 1, stop
			}
			run := func() error {
				_, _, err := runForkLoopStoppingAfterReview(t, a, repo, ws, fork)
				return err
			}
			err := run()
			if kind != "ordinary" {
				if !errors.Is(err, forkctl.ErrRebaseWaiting) {
					t.Fatalf("waiting: %v", err)
				}
				if _, err := os.Stat(filepath.Join(ws, "review.txt")); !os.IsNotExist(err) {
					t.Fatalf("partial update: %v", err)
				}
				groups, err := box.ReviewApprovalGroups(a.cfg, repo)
				if err != nil || len(groups) != 1 || !groups[0].ForkReview() || len(groups[0].Changes) != 2 {
					t.Fatalf("group: %d %v", len(groups), err)
				}
				if code, err := a.answerHostFiles(t.Context(), repo, groups[0].Digest(), kind != "no"); code != 0 || err != nil {
					t.Fatalf("answer: %d %v", code, err)
				}
				if forkspace.GitOut(ws, "rev-parse", "HEAD") != before {
					t.Fatal("approval moved the fork")
				}
				if kind == "changed assignment" {
					if err := os.WriteFile(filepath.Join(queue, tasks.StateDone, id, "state.md"), []byte("changed"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if kind == "outside save" {
					if err := os.WriteFile(filepath.Join(ws, id+".txt"), []byte("editor"), 0600); err != nil {
						t.Fatal(err)
					}
				}
			} else if !errors.Is(err, stop) {
				t.Fatalf("normal review: %v", err)
			}
			err = run()
			if _, statErr := os.Lstat(forkspace.RebaseInstallPath(repo, fork)); !os.IsNotExist(statErr) {
				t.Fatalf("journal still holds the loop: %v, %v", statErr, err)
			}
			if forkspace.GitOut(ws, "config", "box.private") != "" {
				t.Fatal("imported config")
			}
			if kind == "ordinary" || kind == "yes" {
				if !errors.Is(err, stop) || !resumed || len(ran) != 1 || forkspace.GitOut(ws, "rev-parse", "HEAD") != head {
					t.Fatalf("resume: %v %v %v", resumed, ran, err)
				}
			} else if err == nil || resumed || forkspace.GitOut(ws, "rev-parse", "HEAD") != before {
				t.Fatalf("refusal: %v, resumed %v", err, resumed)
			}
		})
	}
}
