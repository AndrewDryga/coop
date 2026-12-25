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
			parent, ws, base, git, id, owner, assignment := workerAssignmentFixture(t)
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

func workerAssignmentFixture(t *testing.T) (parent, ws, base string, git func(...string), id forkspace.Identity, owner tasks.TaskLeaseOwner, assignment tasks.ForkAssignment) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	parent, git = gitrepo.New(t)
	parent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(parent, ".gitignore"), ".coop/\n.agent/\n")
	git("add", ".gitignore")
	git("commit", "-qm", "base")
	ws, err = forkspace.Setup(parent, "writer")
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(parent, "writer")
	if err != nil {
		t.Fatal(err)
	}
	id, err = forkspace.EnsureGenerationLocked(parent, "writer")
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	base = forkspace.GitOut(ws, "rev-parse", "HEAD")
	root := filepath.Join(parent, ".agent", "tasks")
	writeTaskFile(t, filepath.Join(root, stateTodo, "subject", "task.md"), "# Subject\n\n- [x] Reviewed\n")
	writeTaskFile(t, filepath.Join(root, stateTodo, "subject", "state.md"), "# State — Subject\n\n**Status:** in progress\n**Done so far:** verified\n**Next action:** complete\n**Traps:** none\n")
	t.Setenv("TMPDIR", t.TempDir())
	owner = tasks.TaskLeaseOwner{RunID: "review-test", PID: os.Getpid(), Provider: "claude"}
	assignment, err = tasks.AssignForkTask([]string{root}, tasks.ForkAssignmentRequest{AuthorityRepo: parent, Fork: id, WorkspaceRoot: ws, BaselineHead: base, LeaseOwner: owner})
	if err != nil || assignment.Lease == nil {
		t.Fatalf("assignment: %v %v", assignment.Outcome, err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}

	return
}

func TestPrivateWorkerCompletion(t *testing.T) {
	for _, kind := range []string{"ordinary", "custom", "custom crash", "custom stale", "custom no change", "custom signing", "no change", "dirty restart", "advanced", "protected", "crash", "approved", "declined", "concurrent"} {
		t.Run(kind, func(t *testing.T) {
			parent, ws, base, git, id, _, assignment := workerAssignmentFixture(t)
			queue := assignment.Owner.Projection
			rel, err := filepath.Rel(ws, queue)
			if err != nil {
				t.Fatal(err)
			}
			canonical, ok, err := tasks.ReadTaskOwnerRecord(assignment.Task.Root, "subject")
			if err != nil || !ok || canonical.Task == nil {
				t.Fatal("missing owner", err)
			}
			ref := canonical.Task.Ref
			task := &forkspace.ExecutionTaskRef{QueueID: ref.QueueID, TaskID: ref.TaskID, ID: ref.ID, Assignment: assignment.Owner.AssignmentID}
			controller, err := forkspace.BeginExecution(parent, forkspace.ExecutionSpec{Kind: forkspace.ExecutionForkLoop, Role: forkspace.ExecutionRoleController, Workspace: ws, Fork: &id, SourceID: "test-worker"})
			if err != nil {
				t.Fatal(err)
			}
			defer forkspace.EndExecution(parent, controller)
			c, _ := reviewOnlyControl(t, ws, "AUDIT EVIDENCE — subject — gate: checked — findings: none\nREVIEW COMPLETE — PASS — reopened: none")
			ctl := forkctl.New(c.cfg, c.rt, forkctl.Host{})
			custom := strings.HasPrefix(kind, "custom")
			if custom {
				writeTaskFile(t, filepath.Join(ws, ".agent", "loop.yaml"), "mcp: false\nwork:\n  command: [make, task]\n")
			}
			respond := c.boxRun
			dir, head := "", ""
			if kind == "dirty restart" || kind == "advanced" {
				g, _, err := box.OpenForkWorker(c.cfg, c.rt, box.RunSpec{Ctx: t.Context(), Repo: ws, ActivityRepo: parent, ActivityKind: forkspace.ExecutionForkLoop, ActivityTask: task, ForkName: id.Name, ForkGeneration: string(id.Generation), Batch: true, LoopQueues: []string{queue}, Cache: c.cfg.Cache}, base, "")
				if err != nil {
					t.Fatal(err)
				}
				if kind == "advanced" {
					writeTaskFile(t, filepath.Join(g.Dir(), "mine"), "in progress\n")
					writeTaskFile(t, filepath.Join(ws, "theirs"), "landed\n")
					git("-C", ws, "add", "theirs")
					git("-C", ws, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-qm", "concurrent work\n\nCoop-Task: parallel")
					base = forkspace.GitOut(ws, "rev-parse", "HEAD")
				} else {
					writeTaskFile(t, filepath.Join(g.Dir(), ".gitignore"), "unpublished\n")
				}
				if err := g.ParkWorker(); err != nil {
					t.Fatal(err)
				}
			}
			c.boxRun = func(s box.RunSpec) (int, error) {
				if s.TaskTools == nil {
					return respond(s)
				}
				if s.AgentCommand == custom || dir != "" || s.Repo == ws || s.PolicyRepo != ws || s.Workdir != ws || s.AssignedTask != "subject" {
					t.Fatalf("wrong worker %q %q %q", s.Repo, s.PolicyRepo, s.AssignedTask)
				}
				dir = s.Repo
				if kind == "advanced" {
					if data, err := os.ReadFile(filepath.Join(dir, "mine")); err != nil || string(data) != "in progress\n" {
						t.Fatalf("lost draft %v", err)
					}
					if refused, msg := callTaskTool(t, s.TaskTools, "tasks_append_log", map[string]any{"id": "subject", "entry": "Kept the parked draft across a concurrent update."}); refused {
						t.Fatal(msg)
					}
					if refused, msg := callTaskTool(t, s.TaskTools, "tasks_complete", map[string]any{"id": "subject", "unrun_checks": []string{}}); !refused || !strings.Contains(msg, base) {
						t.Fatalf("missing resume guidance: %s", msg)
					}
					git("-C", dir, "merge", "--ff-only", base)
					git("-C", dir, "add", "mine")
				}
				args := map[string]any{"id": "subject", "unrun_checks": []string{}}
				if kind == "no change" || kind == "custom no change" || kind == "dirty restart" {
					args["outcome"] = "already_satisfied"
					args["reason"] = "The existing base implementation meets the task."
					args["evidence"] = "The required checklist and focused inspection passed."
				} else {
					if kind == "protected" {
						writeTaskFile(t, filepath.Join(dir, "Makefile"), "# checks\n")
						git("-C", dir, "add", "Makefile")
					}
					writeTaskFile(t, filepath.Join(dir, "source"), "implemented\n")
					git("-C", dir, "add", "source")
					if kind == "approved" || kind == "declined" {
						writeTaskFile(t, filepath.Join(dir, ".claude/settings.json"), "{}\n")
						git("-C", dir, "add", "-f", ".claude/settings.json")
					}
					git("-C", dir, "config", "worker.test", "private")
					git("-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-qm", "worker\n\nCoop-Task: subject")
				}
				head = forkspace.GitOut(dir, "rev-parse", "HEAD")
				if forkspace.GitOut(ws, "rev-parse", "HEAD") != base {
					t.Fatal("early branch update")
				}
				if refused, text := callTaskTool(t, s.TaskTools, "tasks_append_log", map[string]any{"id": "subject", "entry": "Implemented the change and checked the resulting commit."}); refused {
					t.Fatal(text)
				}
				if refused, text := callTaskTool(t, s.TaskTools, "tasks_complete", args); refused {
					t.Fatalf("completion: %s", text)
				}
				_, err := io.WriteString(s.Stdout, workDone)
				return 0, err
			}
			stopped := errors.New("controller stopped")
			publish := func(ctx context.Context, w tasks.ForkWork) error {
				if kind == "protected" && w.Audit != "protected audit" {
					t.Fatalf("missed audit: %q", w.Audit)
				}
				if w.Custom != custom || w.Before != base || w.Head != head || w.Draft != filepath.Base(dir) {
					t.Fatal("mismatched installation")
				}
				if kind == "crash" || kind == "custom crash" {
					return stopped
				}
				if kind == "concurrent" {
					writeTaskFile(t, filepath.Join(ws, "source"), "editor\n")
				}
				return ctl.PublishWorker(ctx, parent, id, controller, &w)
			}
			spec := RunSpec{Repo: ws, Image: "fixture", Agent: "claude", Queues: []string{rel}, ProposalOutbox: filepath.Join(filepath.Dir(rel), "proposals"), Sink: io.Discard, ForkName: id.Name, ForkGeneration: string(id.Generation), ForkOwner: "test", ActivityRepo: parent, ActivityKind: forkspace.ExecutionForkLoop, ActivityTask: task, PublishWorker: publish, Continue: "coop fork writer", Rotation: rts("work"), MaxTasks: 1}
			code, err := c.Run(spec)
			if custom {
				if kind == "custom crash" {
					if !errors.Is(err, stopped) {
						t.Fatalf("expected interruption: %v", err)
					}
					if err := ctl.PublishWorker(t.Context(), parent, id, controller, nil); err != nil {
						t.Fatal(err)
					}
				} else if err != nil || code != 0 {
					t.Fatalf("custom command: %d %v", code, err)
				}
				if kind == "custom no change" {
					if head != base {
						t.Fatal("no-change command installed work")
					}
					if result, err := tasks.AcceptForkProjection(parent, assignment.Task.Root, "subject", assignment.Owner); err != nil || result.State != tasks.StateDone {
						t.Fatalf("accept %s: %v", result.State, err)
					}
					return
				}
				if kind == "custom signing" {
					cohort, err := tasks.LoadPendingReviews(ws, []string{queue})
					if err != nil {
						t.Fatal(err)
					}
					git("-C", dir, "-c", "user.name=Signer", "-c", "user.email=signer@example.org", "commit", "--amend", "--no-edit", "-q")
					signed := forkspace.GitOut(dir, "rev-parse", "HEAD")
					if err := forkspace.ImportIsolatedObjects(t.Context(), dir, ws, signed); err != nil {
						t.Fatal(err)
					}
					if err := tasks.PrepareWorkerSigning(cohort.Plan, head, signed); err != nil {
						t.Fatal(err)
					}
					git("-C", ws, "update-ref", "HEAD", signed, head)
					head = signed
				}
				if resume, err := tasks.ResumeForkReview(parent, assignment.Owner, "subject"); !resume || err != nil {
					t.Fatalf("missing installed command %v", err)
				}
				if head == "" || forkspace.GitOut(ws, "rev-parse", "HEAD") != head {
					t.Fatal("wrong custom tip")
				}
				if kind == "custom stale" {
					git("-C", ws, "update-ref", "HEAD", base, head)
					if _, err := tasks.AcceptForkProjection(parent, assignment.Task.Root, "subject", assignment.Owner); err == nil {
						t.Fatal("accepted a different head")
					}
					git("-C", ws, "update-ref", "HEAD", head, base)
				}
				writeTaskFile(t, filepath.Join(ws, ".agent", "loop.yaml"), "mcp: false\n")
				resumed, _ := reviewOnlyControl(t, ws, "")
				resumed.boxRun = func(box.RunSpec) (int, error) { t.Fatal("started a provider for installed work"); return 1, nil }
				if code, err := resumed.Run(spec); code != 0 || err != nil {
					t.Fatalf("resume %d: %v", code, err)
				}
				if result, err := tasks.AcceptForkProjection(parent, assignment.Task.Root, "subject", assignment.Owner); err != nil || result.State != tasks.StateDone {
					t.Fatalf("accept %s: %v", result.State, err)
				}
				if pending, err := tasks.LoadPendingReviews(ws, []string{queue}); err != nil || len(pending.Subjects) != 0 {
					t.Fatal("custom receipt not retired", err)
				}
				return
			}
			switch kind {
			case "dirty restart":
				if err == nil || dir == "" || forkspace.GitOut(ws, "rev-parse", "HEAD") != base {
					t.Fatalf("unpublished changes accepted: %v", err)
				}
				if data, err := os.ReadFile(filepath.Join(dir, ".gitignore")); err != nil || string(data) != "unpublished\n" {
					t.Fatal("lost draft", err)
				}
				return
			case "crash":
				if !errors.Is(err, stopped) {
					t.Fatalf("crash simulation: %v", err)
				}
				if err := ctl.PublishWorker(t.Context(), parent, id, controller, nil); err != nil {
					t.Fatal(err)
				}
			case "approved", "declined":
				if !errors.Is(err, forkctl.ErrRebaseWaiting) {
					t.Fatalf("worker bypassed approval: %d %v", code, err)
				}
				if _, err := os.Stat(filepath.Join(ws, "source")); !os.IsNotExist(err) {
					t.Fatal("partial publication", err)
				}
				groups, err := box.ReviewApprovalGroups(c.cfg, parent)
				if err != nil || len(groups) != 1 || len(groups[0].Changes) != 2 {
					t.Fatalf("groups %d: %v", len(groups), err)
				}
				if groups[0].WorkerTask() != "subject" || groups[0].ForkReview() {
					t.Fatal("worker approval misattributed")
				}
				if kind == "declined" {
					if _, err := groups[0].Dismiss(t.Context()); err != nil {
						t.Fatal(err)
					}
					if err := ctl.RecoverRebase(parent, id, controller); err == nil {
						t.Fatal("decline ignored")
					}
					if err := ctl.PublishWorker(t.Context(), parent, id, controller, nil); err != nil {
						t.Fatalf("resubmitted declined work: %v", err)
					}
					if forkspace.GitOut(ws, "rev-parse", "HEAD") != base {
						t.Fatal("declined work installed")
					}
					if err := tasks.PrepareForkProjectionForRun(parent, assignment.Task.Root, "subject", assignment.Owner); err != nil {
						t.Fatal(err)
					}
					if restored, err := tasks.LoadPendingReviews(ws, []string{queue}); err != nil || len(restored.Subjects) != 0 {
						t.Fatalf("decline left review state: %v", err)
					}
					return
				}
				if _, err := groups[0].Publish(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err := ctl.RecoverRebase(parent, id, controller); err != nil {
					t.Fatal(err)
				}
			case "concurrent":
				if err == nil || head == "" {
					t.Fatalf("expected collision: %d %v", code, err)
				}
				if data, err := os.ReadFile(filepath.Join(ws, "source")); err != nil || string(data) != "editor\n" {
					t.Fatalf("lost editor save: %q %v", data, err)
				}
				if pending, err := tasks.PendingForkWorker(parent, id); err != nil || pending != nil {
					t.Fatalf("stuck after refusal %v", err)
				}
				return
			default:
				if code != 0 || err != nil {
					t.Fatalf("work: %d %v", code, err)
				}
			}
			if head == "" || forkspace.GitOut(ws, "rev-parse", "HEAD") != head || forkspace.GitOut(ws, "config", "worker.test") != "" {
				t.Fatal("wrong installed history or settings")
			}
			if kind == "crash" {
				cohort, err := tasks.LoadPendingReviews(ws, []string{queue})
				if err != nil {
					t.Fatal(err)
				}
				// Prepare a distinct copy of exactly this work without moving
				// the fork until the host records its identity.
				git("-C", dir, "-c", "user.name=Signer", "-c", "user.email=signer@example.org", "commit", "--amend", "--no-edit", "-q")
				signed := forkspace.GitOut(dir, "rev-parse", "HEAD")
				if err := forkspace.ImportIsolatedObjects(t.Context(), dir, ws, signed); err != nil {
					t.Fatal(err)
				}
				if err := tasks.PrepareWorkerSigning(cohort.Plan, head, signed); err != nil {
					t.Fatal(err)
				}
				git("-C", ws, "update-ref", "HEAD", base, head)
				if resume, err := tasks.ResumeForkReview(parent, assignment.Owner, "subject"); resume || err == nil {
					t.Fatal("accepted a different tip")
				}
				git("-C", ws, "update-ref", "HEAD", signed, base)
				for range 2 {
					if resume, err := tasks.ResumeForkReview(parent, assignment.Owner, "subject"); !resume || err != nil {
						t.Fatalf("resume signed work %v %v", resume, err)
					}
				}
				head = signed
			}
			if kind == "approved" {
				cohort, err := tasks.LoadPendingReviews(ws, []string{queue})
				if err != nil {
					t.Fatal(err)
				}
				unsigned := head
				c.host.SignWorker = func(repo, from string, plan tasks.PendingReviewPlan) (int, error) {
					if repo != ws || from != base {
						t.Fatal("wrong signing range")
					}
					git("-C", repo, "-c", "user.name=Signer", "-c", "user.email=signer@example.org", "commit", "--amend", "--no-edit", "-q")
					return 1, tasks.PrepareWorkerSigning(plan, unsigned, forkspace.GitOut(ws, "rev-parse", "HEAD"))
				}
				if err := c.signResumedWorker(ws, []string{queue}, &cohort, &head); err != nil {
					t.Fatal(err)
				}
				if head == unsigned || len(cohort.Subjects) != 1 || cohort.Subjects[0].EndHead != head {
					t.Fatal("did not checkpoint signed head")
				}
				if resume, err := tasks.ResumeForkReview(parent, assignment.Owner, "subject"); !resume || err != nil {
					t.Fatalf("resume signing %v %v", resume, err)
				}
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "draft.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("still active", err)
			}
			if err := box.ArchiveWorker(parent, id, task.Assignment, filepath.Base(dir)); err != nil {
				t.Fatal(err)
			}
			if kind == "no change" {
				if head != base {
					t.Fatal("unexpected commit")
				}
				return
			}
			if got := tasks.CommitsForTask(ws, head, "subject"); len(got) != 1 || forkspace.GitOut(ws, "rev-parse", got[0]) != head {
				t.Fatalf("task binding %v", got)
			}
			fresh, _, err := box.OpenForkWorker(c.cfg, c.rt, box.RunSpec{Ctx: t.Context(), Repo: ws, ActivityRepo: parent, ActivityKind: forkspace.ExecutionForkLoop, ActivityTask: task, ForkName: id.Name, ForkGeneration: string(id.Generation), Batch: true, LoopQueues: []string{queue}, Cache: c.cfg.Cache}, head, "")
			if err != nil {
				t.Fatal("reopening", err)
			}
			if fresh.Dir() == dir || forkspace.GitOut(fresh.Dir(), "rev-parse", "HEAD") != head {
				t.Fatal("reused stale checkout")
			}
			if err := fresh.ParkWorker(); err != nil {
				t.Fatal(err)
			}
			if err := ctl.PublishWorker(t.Context(), parent, id, controller, nil); err != nil {
				t.Fatal(err)
			}
		})
	}
}
