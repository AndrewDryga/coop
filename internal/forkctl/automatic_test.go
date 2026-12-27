package forkctl

import (
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"testing"
)

func TestAutoMergeRequiresBoundReviewedCandidateAndGreenGate(t *testing.T) {
	for _, tc := range []string{"ok", "replaced", "partial", "failed", "missing gate"} {
		t.Run(tc, func(t *testing.T) {
			repo, _, root, identity, _ := prepareForkTaskCandidate(t, "auto")
			candidate, ok, err := tasks.ReadForkCandidate(repo, identity)
			if err != nil || !ok {
				t.Fatal(err)
			}
			task := candidate.Assignments[0].Index.Task
			c := namedChecksControl(repo, &checkBoxes{})
			c.cfg.Gate = []string{"true"}
			checks, err := c.gateFor(repo)
			if err != nil {
				t.Fatal(err)
			}
			a := AutoMerge{control: c, parent: "refs/heads/main", checks: checks, selected: map[string]tasks.TaskInstance{task.Ref.ID: task}, Candidate: candidate}
			switch tc {
			case "replaced":
				a.Candidate.ID = "other"
			case "partial":
				a.selected["other"] = task
			case "failed":
				c.checkExit = (&checkBoxes{code: map[string]int{"": 1}}).exit
			case "missing gate":
				c.cfg.Gate = nil
			}
			before := forkspace.GitOut(repo, "rev-parse", "HEAD")
			err = a.Land(repo, identity)
			changed := forkspace.GitOut(repo, "rev-parse", "HEAD") != before
			item, found := mustCurrentTask(t, root, task.Ref.ID)
			if (err == nil) != (tc == "ok") || changed != (tc == "ok") || !found || (item.State == tasks.StateDone) != changed {
				t.Fatalf("land: %v, changed %t, task %s", err, changed, item.State)
			}
		})
	}
}
