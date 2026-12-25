package loop

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkctl"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/loopcfg"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func TestForkReviewVerdict(t *testing.T) {
	for _, kind := range []string{"commit", "outside commit", "no change", "binding", "protected audit", "reopen"} {
		t.Run(kind, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			parent, git := gitrepo.New(t)
			parent, err := filepath.EvalSymlinks(parent)
			if err != nil {
				t.Fatal(err)
			}
			writeTaskFile(t, filepath.Join(parent, ".gitignore"), ".coop/\n.agent/\n")
			git("add", ".gitignore")
			git("commit", "-qm", "base")
			ws, err := forkspace.Setup(parent, "writer")
			if err != nil {
				t.Fatal(err)
			}
			unlock, err := forkspace.LockState(parent, "writer")
			if err != nil {
				t.Fatal(err)
			}
			id, err := forkspace.EnsureGenerationLocked(parent, "writer")
			unlock()
			if err != nil {
				t.Fatal(err)
			}
			base := forkspace.GitOut(ws, "rev-parse", "HEAD")
			root := filepath.Join(parent, ".agent", "tasks")
			writeTaskFile(t, filepath.Join(root, stateTodo, "subject", "task.md"), "# Subject\n\n- [x] Reviewed\n")
			t.Setenv("TMPDIR", t.TempDir())
			owner := tasks.TaskLeaseOwner{RunID: "review-test", PID: os.Getpid(), Provider: "claude"}
			assignment, err := tasks.AssignForkTask([]string{root}, tasks.ForkAssignmentRequest{AuthorityRepo: parent, Fork: id, WorkspaceRoot: ws, BaselineHead: base, LeaseOwner: owner})
			if err != nil || assignment.Lease == nil {
				t.Fatalf("assignment: %v %v", assignment.Outcome, err)
			}
			if err := assignment.Lease.Release(); err != nil {
				t.Fatal(err)
			}
			queue := assignment.Owner.Projection
			hosts := []string{queue}
			plan, err := tasks.NewPendingReviewPlan(ws, hosts, base, "fixture", "coop fork writer", tasks.PendingReviewStage{Targets: []string{"claude"}, Prompt: "review", Writes: "repo"}, 5, false, tasks.PendingReviewStage{}, false)
			if err != nil {
				t.Fatal(err)
			}
			current := func() tasks.Item {
				item, ok, err := tasks.CurrentTask(queue, "subject")
				if err != nil || !ok {
					t.Fatal(err)
				}
				return item
			}
			lease, _, err := tasks.TryTaskLease(queue, current(), owner)
			if err != nil || lease == nil {
				t.Fatal(err)
			}
			commit := func(dir, name, msg string) {
				writeTaskFile(t, filepath.Join(dir, name), msg+"\n")
				git("-C", dir, "add", name)
				git("-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-qm", msg)
			}
			if kind == "protected audit" {
				writeTaskFile(t, filepath.Join(ws, ".agent/loop.yaml"), "between:\n  writes: repo\n")
				writeTaskFile(t, filepath.Join(ws, "Makefile"), "check:\n\ttrue\n")
				git("-C", ws, "add", "Makefile")
			}
			commit(ws, "source", "worker\n\nCoop-Task: subject")
			if err := tasks.MoveTaskDir(queue, current(), tasks.StateDone); err != nil {
				t.Fatal(err)
			}
			if err := tasks.FinalizeQueuedCompletion(tasks.QueuedTask{Root: queue, Item: current()}); err != nil {
				t.Fatal(err)
			}
			if err := lease.MarkCompletedForReview(ws, current(), plan, false); err != nil {
				t.Fatal(err)
			}
			if err := lease.Release(); err != nil {
				t.Fatal(err)
			}
			subjects := []string{"subject"}
			head := forkspace.GitOut(ws, "rev-parse", "HEAD")
			if kind != "protected audit" {
				head, err = tasks.BeginPendingReviewRound(hosts, subjects, 1)
			}
			if err != nil {
				t.Fatal(err)
			}
			cohort, err := tasks.LoadPendingReviews(ws, hosts)
			if err != nil || len(cohort.Subjects) != 1 {
				t.Fatalf("cohort %v: %v", cohort.IDs(), err)
			}
			controller, err := forkspace.BeginExecution(parent, forkspace.ExecutionSpec{Kind: forkspace.ExecutionForkLoop, Role: forkspace.ExecutionRoleController, Workspace: ws, Fork: &id, SourceID: "review-test"})
			if err != nil {
				t.Fatal(err)
			}
			defer forkspace.EndExecution(parent, controller)
			c, _ := reviewOnlyControl(t, ws, "AUDIT EVIDENCE — subject — gate: inspected — findings: none\nREVIEW COMPLETE — PASS — reopened: none")
			c.net = newNetworkLog()
			c.activityRepo, c.activityKind, c.forkGeneration, c.forkOwner = parent, forkspace.ExecutionForkLoop, string(id.Generation), "test"
			c.activityTask = &forkspace.ExecutionTaskRef{ID: "subject", Assignment: assignment.Owner.AssignmentID}
			c.runID = "review-test"
			ctrl := forkctl.New(c.cfg, c.rt, forkctl.Host{})
			c.publishReview = func(ctx context.Context, u tasks.ForkReviewUpdate, p tasks.PendingReviewPlan, before, dir, after string) error {
				err := ctrl.InstallReview(ctx, parent, controller, assignment.Owner, u, p, before, dir, after)
				if err == nil && kind == "outside commit" {
					commit(ws, "outside", "outside")
				}
				return err
			}
			respond := c.boxRun
			c.boxRun = func(spec box.RunSpec) (int, error) {
				if spec.Repo == ws || spec.PolicyRepo != ws || spec.RepoReadOnly || spec.TaskTools != nil {
					t.Fatal("wrong review workspace")
				}
				if kind != "no change" {
					msg := "review change"
					if kind == "binding" {
						msg += "\n\nCoop-Task: subject"
					}
					if kind == "protected audit" {
						writeTaskFile(t, filepath.Join(spec.Repo, ".claude/settings.json"), "{}\n")
						git("-C", spec.Repo, "add", "-f", ".claude/settings.json")
					}
					commit(spec.Repo, "reviewed", msg)
					if forkspace.GitOut(ws, "rev-parse", "HEAD") != head {
						t.Fatal("early branch advance")
					}
				}
				return respond(spec)
			}
			command := func(_ string, prompt, _ string, _ bool) ([]string, bool, bool) {
				return []string{"claude", "-p", prompt}, true, true
			}
			stage := "signoff"
			if kind == "protected audit" {
				stage = kind
			}
			run, err := c.runReviewVerdict(t.Context(), ws, "image", rts("test"), id.Name, "review", reviewActivity(stage, subjects), command, hosts, subjects, head, &plan, loopcfg.ReviewWritesRepo, io.Discard, nil, nil, nil)
			if kind == "protected audit" {
				if !errors.Is(err, forkctl.ErrRebaseWaiting) {
					t.Fatalf("approval: %v", err)
				}
				groups, err := box.ReviewApprovalGroups(c.cfg, parent)
				if err != nil || len(groups) != 1 {
					t.Fatalf("approval groups: %v %v", len(groups), err)
				}
				if _, err := groups[0].Publish(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err := ctrl.RecoverRebase(parent, id, controller); err != nil {
					t.Fatal(err)
				}
				resume, err := tasks.ResumeForkReview(parent, assignment.Owner, "subject")
				if err != nil || !resume {
					t.Fatalf("resume: %v %v", resume, err)
				}
				c2, count := reviewOnlyControl(t, ws, "AUDIT EVIDENCE — subject — gate: inspected — findings: none\nREVIEW COMPLETE — PASS — reopened: none")
				respond := c2.boxRun
				c2.boxRun = func(spec box.RunSpec) (int, error) {
					if *count == 0 && (!strings.Contains(strings.Join(spec.Cmd, " "), "PROTECTED CHANGE") || spec.Repo == ws) {
						t.Fatal("skipped private gate audit")
					}
					return respond(spec)
				}
				rel, err := filepath.Rel(ws, queue)
				if err != nil {
					t.Fatal(err)
				}
				code, err := c2.Run(RunSpec{Repo: ws, Image: "fixture", Agent: "claude", Queues: []string{rel}, Sink: io.Discard, ForkName: id.Name, ForkGeneration: string(id.Generation), ForkOwner: "test", ActivityRepo: parent, ActivityKind: forkspace.ExecutionForkLoop, ActivityTask: c.activityTask, PublishReview: c.publishReview, ReviewOnly: true, Continue: "coop fork writer", Rotation: rts("work")})
				if code != 0 || err != nil || *count != 2 {
					t.Fatalf("audit and signoff: %d, %v, %d", code, err, *count)
				}
				return
			}
			if kind == "binding" || kind == "outside commit" {
				if !errors.Is(err, tasks.ErrCompletionWindowAudit) || len(run.commits) != 0 {
					t.Fatalf("did not refuse: %v %v", run.commits, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if kind == "reopen" {
				_, err := applyReviewVerdictInRepo(ws, hosts, subjects, "AUDIT EVIDENCE — subject — gate: checked — findings: missing assertion\nREVIEW COMPLETE — FAIL — reopened: subject")
				if err != nil {
					t.Fatal(err)
				}
				if resume, err := tasks.ResumeForkReview(parent, assignment.Owner, "subject"); err != nil || resume {
					t.Fatalf("resume of reopened task: %v %v", resume, err)
				}
				return
			}
			if (kind == "commit") != (len(run.commits) == 1 && run.reviewEnd != "" && run.forkUpdate != nil) {
				t.Fatalf("review commits: %v %s", run.commits, run.reviewEnd)
			}
			checkpointReviewRecords(cohort.Subjects, run)
			if err := tasks.ClearPendingReviews(hosts, cohort.Subjects); err != nil {
				t.Fatal(err)
			}
		})
	}
}
