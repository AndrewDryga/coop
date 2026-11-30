package loop

import (
	"context"
	"fmt"
	"io"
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
					writeTaskFile(t, filepath.Join(repo, "review-fix.txt"), "reviewer fix\n")
					git("add", "review-fix.txt")
					git("commit", "-qm", "reviewer fix")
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
