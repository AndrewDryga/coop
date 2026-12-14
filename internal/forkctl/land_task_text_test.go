package forkctl

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/tasks"
)

// A person edits the project's task.md while a fork's finished task waits for its merge. The merge
// replaced that file with the fork's copy, so the edit was lost. A changed checklist now stops the
// merge before anything lands, with both files named; once the checklist is the fork's again the
// merge lands and the person's other text stays in the landed task.
func TestMergeKeepsOrStopsOnATaskEditMadeDuringReview(t *testing.T) {
	const note = "Reviewed on the host: the cached packages are enough."
	for _, isolated := range []bool{false, true} {
		t.Run(map[bool]string{false: "shared", true: "isolated"}[isolated], func(t *testing.T) {
			repo, _, root, identity, c := prepareForkTaskCandidateMode(t, "task-text-land", isolated, true, nil)
			item, _ := mustCurrentTask(t, root, "canonical-task")
			project := filepath.Join(item.Dir, "task.md")
			_, fork, err := tasks.ForkTaskFiles(repo, root, "canonical-task")
			if err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(project)
			if err != nil {
				t.Fatal(err)
			}
			edited := strings.Replace(string(body), "- [x] required checks passed\n", note+"\n- [x] required checks passed\n", 1)
			writeTaskFile(t, project, strings.Replace(edited, "- [x] required", "- [ ] required", 1))

			landed, err := mergeOneForTest(t, c, repo, "", identity.Name, false)
			var differs *tasks.TaskChecklistDiffersError
			if landed || !errors.As(err, &differs) || !strings.Contains(err.Error(), project) || !strings.Contains(err.Error(), fork) {
				t.Fatalf("merge over a changed checklist = (%v, %v); want a refusal naming %s and %s", landed, err, project, fork)
			}
			if pathExists(filepath.Join(repo, "feature.txt")) {
				t.Fatal("the fork's work landed although the merge refused")
			}
			if _, ok, err := readLandIntent(repo, identity); err != nil || ok {
				t.Fatalf("land journal after the refusal = %v, %v", ok, err)
			}
			if current, _ := mustCurrentTask(t, root, "canonical-task"); current.State == tasks.StateDone {
				t.Fatal("the task was completed although the merge refused")
			}

			writeTaskFile(t, project, edited)
			if landed, err := mergeOneForTest(t, c, repo, "", identity.Name, false); err != nil || !landed {
				t.Fatalf("merge with the fork's checklist = (%v, %v)", landed, err)
			}
			done, ok := mustCurrentTask(t, root, "canonical-task")
			if !ok || done.State != tasks.StateDone {
				t.Fatalf("task after the merge = %+v, ok=%v", done, ok)
			}
			if text, _ := os.ReadFile(filepath.Join(done.Dir, "task.md")); !strings.Contains(string(text), note) || !strings.Contains(string(text), "- [x] required checks passed") {
				t.Fatalf("landed task.md lost the person's edit or the fork's tick:\n%s", text)
			}
		})
	}
}
