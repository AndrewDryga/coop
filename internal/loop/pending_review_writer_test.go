package loop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/loopcfg"
	"github.com/AndrewDryga/coop/internal/tasks"
)

func TestPendingReviewWritableReviewerKeepsItsFullRange(t *testing.T) {
	for _, mode := range []string{"review fix", "no change after merge", "inherited open range"} {
		t.Run(mode, func(t *testing.T) {
			repo, root, git := pendingReviewRepoWithGit(t, "subject", "queued", 3)
			cohort, err := tasks.LoadPendingReviews(repo, []string{root})
			if err != nil {
				t.Fatal(err)
			}
			plan := cohort.Plan
			oldEnd := cohort.Subjects[0].EndHead
			switch mode {
			case "no change after merge":
				side := forkspace.GitOut(repo, "commit-tree", "-p", plan.BaseHead, "-m", "later side work", plan.BaseHead+"^{tree}")
				git("merge", "-q", "--no-ff", "--no-edit", side)
			case "inherited open range":
				if err := tasks.CheckpointPendingReviewEnd(plan, "", nil); err != nil {
					t.Fatal(err)
				}
				git("commit", "-q", "--allow-empty", "-m", "unfinished attempt")
			}
			roundHead, err := tasks.BeginPendingReviewRound([]string{root}, []string{"subject"}, 1)
			if err != nil {
				t.Fatal(err)
			}
			cohort, err = tasks.LoadPendingReviews(repo, []string{root})
			if err != nil {
				t.Fatal(err)
			}
			c, _ := reviewOnlyControl(t, repo, "")
			c.net = newNetworkLog()
			c.runID = "review-end-test"
			c.boxRun = func(spec box.RunSpec) (int, error) {
				if mode == "review fix" {
					if spec.Repo == repo || spec.PolicyRepo != repo {
						t.Fatal("shared reviewer workspace")
					}
					writeTaskFile(t, filepath.Join(spec.Repo, "review-fix.txt"), "reviewer fix\n")
					runWorkerGit(git, spec.Repo, "add", "review-fix.txt")
					runWorkerGit(git, spec.Repo, "commit", "-qm", "reviewer fix")
				}
				verdict := "AUDIT EVIDENCE — subject — gate: inspected — findings: none\nREVIEW COMPLETE — PASS — reopened: none"
				_, _ = fmt.Fprintf(spec.Stdout, "{\"type\":\"assistant\",\"message\":{\"content\":[{\"type\":\"text\",\"text\":%q}]}}\n", verdict)
				_, _ = fmt.Fprintln(spec.Stdout, `{"type":"result","subtype":"success","num_turns":1,"duration_ms":1}`)
				return 0, nil
			}
			command := func(_ string, prompt, _ string, _ bool) ([]string, bool, bool) {
				return []string{"claude", "-p", prompt}, true, true
			}
			rot := ladder.NewRotation([]agents.Target{{Provider: "claude", Accounts: []string{"test"}}})
			run, err := c.runReviewVerdict(context.Background(), repo, "image", rot, "", "review", "signoff", command,
				[]string{root}, []string{"subject"}, roundHead, &plan, loopcfg.ReviewWritesRepo, io.Discard, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			checkpointReviewRecords(cohort.Subjects, run)
			current, err := tasks.LoadPendingReviews(repo, []string{root})
			if err != nil || len(current.Subjects) != 1 {
				t.Fatalf("review records = %+v, %v", current, err)
			}
			wantEnd := oldEnd
			if mode == "review fix" {
				wantEnd = forkspace.GitOut(repo, "rev-parse", "HEAD")
			} else if mode == "inherited open range" {
				wantEnd = ""
			}
			if current.Subjects[0].EndHead != wantEnd {
				t.Fatalf("review endpoint = %q, want %q", current.Subjects[0].EndHead, wantEnd)
			}
			changes, err := finalVerificationChanges(repo, plan.BaseHead, nil, current.Subjects...)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "review fix" && !strings.Contains(changes.stat, "review-fix.txt") {
				t.Fatalf("verification omitted reviewer fix: %+v", changes)
			}
			if mode == "inherited open range" && len(changes.misc) != 1 {
				t.Fatalf("verification narrowed away the interrupted attempt: %+v", changes)
			}
			if err := tasks.ClearPendingReviews([]string{root}, cohort.Subjects); err != nil {
				t.Fatalf("host checkpoint invalidated expected verdict records: %v", err)
			}
		})
	}
}

func TestLocalReviewApproval(t *testing.T) {
	for _, mode := range []string{"approved", "declined", "task changed", "host changed", "between audit"} {
		t.Run(mode, func(t *testing.T) {
			repo, root, git := pendingReviewRepoWithGit(t, "subject", "queued", 3)
			hosts, ids := []string{root}, []string{"subject"}
			cohort, err := tasks.LoadPendingReviews(repo, hosts)
			if err != nil {
				t.Fatal(err)
			}
			activity := "signoff"
			head := forkspace.GitOut(repo, "rev-parse", "HEAD")
			if mode == "between audit" {
				activity = mode
				err = tasks.BeginLocalAudit(hosts, cohort.Subjects, activity)
			} else {
				_, err = tasks.BeginPendingReviewRound(hosts, ids, 1)
			}
			if err != nil {
				t.Fatal(err)
			}
			const verdict = "AUDIT EVIDENCE — subject — gate: inspected — findings: none\nREVIEW COMPLETE — PASS — reopened: none"
			c, calls := reviewOnlyControl(t, repo, verdict)
			c.net = newNetworkLog()
			c.runID = "resume"
			response := c.boxRun
			const file = ".claude/settings.json"
			c.boxRun = func(spec box.RunSpec) (int, error) {
				writeTaskFile(t, filepath.Join(spec.Repo, file), "{}\n")
				runWorkerGit(git, spec.Repo, "add", "-f", file)
				runWorkerGit(git, spec.Repo, "commit", "-qm", "review input")
				return response(spec)
			}
			attempt := func() (reviewRunResult, error) {
				rot := ladder.NewRotation([]agents.Target{{Provider: "claude", Accounts: []string{"test"}}})
				command := func(_ string, prompt, _ string, _ bool) ([]string, bool, bool) {
					return []string{"claude", "-p", prompt}, true, true
				}
				return c.runReviewVerdict(t.Context(), repo, "image", rot, "", "review", activity, command, hosts, ids, head, &cohort.Plan, loopcfg.ReviewWritesRepo, io.Discard, nil, nil, nil)
			}
			if _, err := attempt(); !errors.Is(err, box.ErrLocalApproval) {
				t.Fatalf("want approval: %v", err)
			}
			cohort, err = tasks.LoadPendingReviews(repo, hosts)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "between audit" {
				if _, err := tasks.OpenPendingReviewRange(cohort.Plan); err != nil {
					t.Fatal(err)
				}
				cohort, err = tasks.LoadPendingReviews(repo, hosts)
				if err != nil || cohort.Subjects[0].EndHead != "" {
					t.Fatalf("open recovery: %v", err)
				}
				if _, err := signoffChanges(repo, cohort.Plan.BaseHead, head, nil, cohort.Subjects); err != nil {
					t.Fatal(err)
				}
				if _, stage := interruptedAudit(cohort); stage != mode {
					t.Fatalf("lost stage %q", stage)
				}
			}
			groups, err := box.ReviewApprovalGroups(c.cfg, repo)
			if err != nil || len(groups) != 1 {
				t.Fatalf("groups %d %v", len(groups), err)
			}
			if mode == "declined" {
				_, err = groups[0].Dismiss(t.Context())
			} else {
				_, err = groups[0].Publish(t.Context())
			}
			if err != nil {
				t.Fatal(err)
			}
			if forkspace.GitOut(repo, "rev-parse", "HEAD") != head {
				t.Fatal("moved before resume")
			}
			switch mode {
			case "task changed":
				item, ok, err := tasks.CurrentTask(root, "subject")
				if err != nil || !ok {
					t.Fatal(err)
				}
				writeTaskFile(t, filepath.Join(item.Dir, "log.md"), "changed")
			case "host changed":
				file := strings.Split(forkspace.GitOut(repo, "ls-files"), "\n")[0]
				writeTaskFile(t, filepath.Join(repo, file), "host change\n")
			}
			run, err := attempt()
			if *calls != 1 {
				t.Fatalf("paid for %d reviews", *calls)
			}
			data, readErr := os.ReadFile(filepath.Join(repo, file))
			if mode == "approved" || mode == "between audit" {
				if err != nil || len(run.commits) != 1 || string(data) != "{}\n" {
					t.Fatalf("resume commits %v: %v / %v", run.commits, err, readErr)
				}
				if mode == "between audit" {
					checkpointReviewRecords(cohort.Subjects, run)
					if err := tasks.FinishPendingAudit(hosts, cohort.Subjects); err != nil {
						t.Fatal(err)
					}
				}
			} else if err == nil || !os.IsNotExist(readErr) || forkspace.GitOut(repo, "rev-parse", "HEAD") != head {
				t.Fatalf("stale update: %v / %v", err, readErr)
			}
		})
	}
}

func TestLocalReviewUnboundRestart(t *testing.T) {
	repo, root, git := pendingReviewRepoWithGit(t, "subject", "queued", 3)
	c, _ := reviewOnlyControl(t, repo, "")
	original, err := snapshotReviewSource(repo)
	if err != nil {
		t.Fatal(err)
	}
	open := func() *forkReviewAttempt {
		a, err := c.startLocalReview(t.Context(), repo, "verify: unbound changes", []string{root}, nil, nil, nil, original)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	old := open()
	dir := old.gate.Dir()
	runWorkerGit(git, dir, "commit", "--allow-empty", "-qm", "interrupted review")
	if err := old.gate.ParkWorker(); err != nil {
		t.Fatal(err)
	}
	next := open()
	if next.gate.Dir() == dir || next.start.head != original.head || forkspace.GitOut(dir, "rev-parse", "HEAD") == original.head {
		t.Fatal("reused or lost interrupted changes")
	}
	if err := next.close(); err != nil {
		t.Fatal(err)
	}
}
