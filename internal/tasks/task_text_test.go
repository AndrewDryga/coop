package tasks

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const handoffTaskText = "---\nrank: 1\n---\n# host\n\n**Approach:** download the packages.\n\n## Subtasks\n\n- [ ] write the docs\n"

// taskHandoff is one task a fork holds, with the two task.md files a host handoff edits.
type taskHandoff struct {
	t          *testing.T
	root, repo string
	request    ForkAssignmentRequest
	owner      ForkTaskOwner
}

func newTaskHandoff(t *testing.T) *taskHandoff {
	t.Helper()
	h := &taskHandoff{t: t, root: filepath.Join(t.TempDir(), "tasks"), repo: filepath.Join(t.TempDir(), "repo")}
	writeTaskFile(t, filepath.Join(h.root, StateTodo, "host", "task.md"), handoffTaskText)
	workspace, identity := testAssignmentFork(t, h.repo, "worker")
	h.request = ForkAssignmentRequest{AuthorityRepo: h.repo, Fork: identity, WorkspaceRoot: workspace, BaselineHead: strings.Repeat("a", 40), LeaseOwner: testLeaseOwner()}
	h.owner = h.resume().Owner
	return h
}

// resume is the fork's next pass taking the task, with the lease released as after a run.
func (h *taskHandoff) resume() ForkAssignment {
	h.t.Helper()
	a, err := AssignForkTask([]string{h.root}, h.request)
	if err != nil || a.Lease == nil {
		h.t.Fatalf("assign: %+v %v", a, err)
	}
	if err := a.Lease.Release(); err != nil {
		h.t.Fatal(err)
	}
	return a
}

func (h *taskHandoff) accept() ProjectionResult {
	h.t.Helper()
	result, err := AcceptForkProjection(h.repo, h.root, "host", h.owner)
	if err != nil {
		h.t.Fatal(err)
	}
	return result
}

// pauseForHost is the worker asking for a host session and the fork handing its copy back.
func (h *taskHandoff) pauseForHost(reason string) ProjectionResult {
	h.t.Helper()
	if err := setTaskNeedsHost(filepath.Dir(h.forkFile()), reason); err != nil {
		h.t.Fatal(err)
	}
	return h.accept()
}

// finish is the worker ticking the checklist and completing the task in its copy, and the fork
// handing the finished copy back.
func (h *taskHandoff) finish() ProjectionResult {
	h.t.Helper()
	h.edit(h.forkFile(), "- [ ] write the docs", "- [x] write the docs")
	projection, err := os.OpenRoot(h.owner.Projection)
	if err != nil {
		h.t.Fatal(err)
	}
	defer projection.Close()
	if err := moveProjectedTask(projection, StateInProgress, StateDone, "host"); err != nil {
		h.t.Fatal(err)
	}
	return h.accept()
}

// review is the fork's final review passing: the finished task now waits for coop fork merge.
func (h *taskHandoff) review() ForkCandidate {
	h.t.Helper()
	candidate, published, err := reviewAndPublishForkCandidate(h.t, h.repo, h.request.Fork, strings.Repeat("b", 40), strings.Repeat("c", 40))
	if err != nil || !published {
		h.t.Fatalf("publish candidate = %+v, %v, %v", candidate, published, err)
	}
	return candidate
}

func (h *taskHandoff) projectFile() string {
	return filepath.Join(mustTask(h.t, h.root, "host").Dir, "task.md")
}

func (h *taskHandoff) forkFile() string {
	return filepath.Join(mustTask(h.t, h.owner.Projection, "host").Dir, "task.md")
}

func (h *taskHandoff) read(path string) string {
	h.t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		h.t.Fatal(err)
	}
	return string(data)
}

// edit replaces old with new in the file at path, and fails when old is not there.
func (h *taskHandoff) edit(path, old, new string) {
	h.t.Helper()
	text := h.read(path)
	if !strings.Contains(text, old) {
		h.t.Fatalf("%s does not hold %q:\n%s", path, old, text)
	}
	writeTaskFile(h.t, path, strings.Replace(text, old, new, 1))
}

func (h *taskHandoff) clearHostWait(path string) {
	h.t.Helper()
	if err := setTaskNeedsHost(filepath.Dir(path), ""); err != nil {
		h.t.Fatal(err)
	}
}

const (
	hostEvidence = "\nHost check: npm test passed offline with the cached packages.\n"
	hostApproach = "**Approach:** use the cached packages, download nothing."
)

// The QA case: the person records the host result and a new approach in the project's task.md alone
// and removes needs_host there. The fork's agent must see both, and they must survive when that
// agent asks for the host again.
func TestProjectOnlyTaskEditReachesTheForkAndSurvivesTheNextHandBack(t *testing.T) {
	h := newTaskHandoff(t)
	h.pauseForHost("fetch the npm packages")
	h.edit(h.projectFile(), "**Approach:** download the packages.", hostApproach)
	h.edit(h.projectFile(), "- [ ] write the docs\n", "- [ ] write the docs\n"+hostEvidence)
	h.clearHostWait(h.projectFile())

	resumed := h.resume()
	if !resumed.ProjectTaskCopied {
		t.Fatal("the resume did not report that it copied the project's task.md")
	}
	fork := h.read(h.forkFile())
	if !strings.Contains(fork, hostApproach) || !strings.Contains(fork, hostEvidence) || strings.Contains(fork, needsHostField) {
		t.Fatalf("fork copy after the resume:\n%s", fork)
	}

	// The agent ticks its subtask and asks for the host again.
	h.edit(h.forkFile(), "- [ ] write the docs", "- [x] write the docs")
	h.pauseForHost("publish the docs")
	project := h.read(h.projectFile())
	for _, want := range []string{hostApproach, hostEvidence, "- [x] write the docs", `needs_host: "publish the docs"`} {
		if !strings.Contains(project, want) {
			t.Fatalf("project task.md lost %q:\n%s", want, project)
		}
	}
	if blocked, err := AssignForkTask([]string{h.root}, h.request); err != nil || blocked.Outcome != ForkAssignmentUnavailable || blocked.Task.Item.NeedsHost != "publish the docs" {
		t.Fatalf("the newer wait did not hold the fork: %+v %v", blocked, err)
	}
}

// The documented handoff: results go into the fork's copy and needs_host leaves both files. The
// fork's text is the newer one, nothing is copied over it, and it reaches the project.
func TestTwoCopyHandoffKeepsTheForkText(t *testing.T) {
	h := newTaskHandoff(t)
	h.pauseForHost("fetch the npm packages")
	h.edit(h.forkFile(), "- [ ] write the docs\n", "- [ ] write the docs\n"+hostEvidence)
	h.clearHostWait(h.forkFile())
	h.clearHostWait(h.projectFile())

	if resumed := h.resume(); resumed.ProjectTaskCopied {
		t.Fatal("the resume copied the project's older task.md over the fork's results")
	}
	if fork := h.read(h.forkFile()); !strings.Contains(fork, hostEvidence) || strings.Contains(fork, needsHostField) {
		t.Fatalf("fork copy after the resume:\n%s", fork)
	}
	h.accept()
	if project := h.read(h.projectFile()); !strings.Contains(project, hostEvidence) {
		t.Fatalf("the fork's results did not reach the project:\n%s", project)
	}
}

// Text changed in both files, differently: the resume stops, names both files and changes neither.
// Once a person makes them the same, the same assignment resumes.
func TestTaskTextChangedInBothCopiesStopsTheResume(t *testing.T) {
	h := newTaskHandoff(t)
	h.pauseForHost("fetch the npm packages")
	h.edit(h.projectFile(), "**Approach:** download the packages.", hostApproach)
	h.clearHostWait(h.projectFile())
	h.edit(h.forkFile(), "- [ ] write the docs\n", "- [ ] write the docs\n"+hostEvidence)
	h.clearHostWait(h.forkFile())
	projectBefore, forkBefore := h.read(h.projectFile()), h.read(h.forkFile())

	a, err := AssignForkTask([]string{h.root}, h.request)
	var differ *TaskCopiesDifferError
	if !errors.As(err, &differ) || a.Lease != nil {
		t.Fatalf("resume = %+v, %v; want a TaskCopiesDifferError", a, err)
	}
	if differ.ID != "host" || differ.Project != h.projectFile() || differ.Fork != h.forkFile() {
		t.Fatalf("named files = %+v, want %s and %s", differ, h.projectFile(), h.forkFile())
	}
	if h.read(h.projectFile()) != projectBefore || h.read(h.forkFile()) != forkBefore {
		t.Fatal("the refused resume changed a task.md")
	}
	// The stop holds on the next try too, and is not a lease left behind.
	if _, err := AssignForkTask([]string{h.root}, h.request); !errors.As(err, &differ) {
		t.Fatalf("second resume = %v, want the same stop", err)
	}

	h.edit(h.forkFile(), "**Approach:** download the packages.", hostApproach)
	h.edit(h.projectFile(), "- [ ] write the docs\n", "- [ ] write the docs\n"+hostEvidence)
	if resumed := h.resume(); resumed.ProjectTaskCopied || resumed.Owner.AssignmentID != h.owner.AssignmentID {
		t.Fatalf("resume after the files matched: %+v", resumed)
	}
	// The matching text is the new common text: a later tick in the fork is the only change.
	h.edit(h.forkFile(), "- [ ] write the docs", "- [x] write the docs")
	h.accept()
	if project := h.read(h.projectFile()); !strings.Contains(project, "- [x] write the docs") || !strings.Contains(project, hostApproach) {
		t.Fatalf("project task.md after the hand-back:\n%s", project)
	}
}

// A reason the fork's copy gained after its hand-back stays when the project's text is copied in.
func TestProjectTaskEditKeepsANewerForkWait(t *testing.T) {
	h := newTaskHandoff(t)
	h.pauseForHost("fetch the npm packages")
	if err := setTaskNeedsHost(filepath.Dir(h.forkFile()), "new requirement"); err != nil {
		t.Fatal(err)
	}
	h.edit(h.projectFile(), "**Approach:** download the packages.", hostApproach)
	h.clearHostWait(h.projectFile())

	if resumed := h.resume(); !resumed.ProjectTaskCopied {
		t.Fatal("the project's text was not copied")
	}
	fork := h.read(h.forkFile())
	if !strings.Contains(fork, hostApproach) || !strings.Contains(fork, `needs_host: "new requirement"`) {
		t.Fatalf("fork copy lost the project's text or its newer wait:\n%s", fork)
	}
	h.accept()
	if project := mustTask(t, h.root, "host"); project.NeedsHost != "new requirement" {
		t.Fatalf("project wait = %q, want the fork's newer one", project.NeedsHost)
	}
}

// A person edits the project's task.md while the fork's agent works. The hand-back keeps that text
// and still takes the fork's needs_host line. Text only the project changed is copied on the next
// resume; text the agent changed too stops it.
func TestHandBackKeepsProjectTextEditedWhileTheForkWorked(t *testing.T) {
	for _, both := range []bool{false, true} {
		t.Run(map[bool]string{false: "project only", true: "both"}[both], func(t *testing.T) {
			h := newTaskHandoff(t)
			h.edit(h.projectFile(), "**Approach:** download the packages.", hostApproach)
			if both {
				h.edit(h.forkFile(), "- [ ] write the docs", "- [x] write the docs")
			}
			handed := h.pauseForHost("fetch the npm packages")
			project := h.read(h.projectFile())
			if !strings.Contains(project, hostApproach) || !strings.Contains(project, `needs_host: "fetch the npm packages"`) {
				t.Fatalf("project task.md after the hand-back:\n%s", project)
			}
			// The hand-back names the two files only when the next resume will stop on them.
			if (handed.TaskCopiesDiffer != nil) != both {
				t.Fatalf("hand-back named the two files = %+v, want that only when both changed", handed.TaskCopiesDiffer)
			}
			h.clearHostWait(h.projectFile())
			h.clearHostWait(h.forkFile())
			a, err := AssignForkTask([]string{h.root}, h.request)
			var differ *TaskCopiesDifferError
			if both {
				if !errors.As(err, &differ) {
					t.Fatalf("resume = %+v, %v; want a TaskCopiesDifferError", a, err)
				}
				if *handed.TaskCopiesDiffer != *differ || differ.Project != h.projectFile() || differ.Fork != h.forkFile() {
					t.Fatalf("hand-back named %+v, the resume %+v; want the project's %s and the fork's %s from both",
						handed.TaskCopiesDiffer, differ, h.projectFile(), h.forkFile())
				}
				if fork := h.read(h.forkFile()); !strings.Contains(fork, "- [x] write the docs") {
					t.Fatalf("the fork's tick was lost:\n%s", fork)
				}
				return
			}
			if err != nil || !a.ProjectTaskCopied {
				t.Fatalf("resume = %+v, %v", a, err)
			}
			defer a.Lease.Release()
			if fork := h.read(h.forkFile()); !strings.Contains(fork, hostApproach) {
				t.Fatalf("fork copy after the resume:\n%s", fork)
			}
		})
	}
}

// Reordering another task renumbers this task's rank line in the project. That is Coop's edit, not
// a person's text, so it neither stops a resume nor keeps the fork's text out of the project. The
// rank is the project's field: the hand-back that brings the fork's text leaves it as it was set
// there, where the fork's copy still holds the rank from when the fork took the task.
func TestRankRenumberIsNotATaskTextChange(t *testing.T) {
	h := newTaskHandoff(t)
	h.edit(h.projectFile(), "rank: 1", "rank: 7")
	h.edit(h.forkFile(), "- [ ] write the docs", "- [x] write the docs")
	if handed := h.pauseForHost("fetch the npm packages"); handed.TaskCopiesDiffer != nil {
		t.Fatalf("a rank change was reported as two changed files: %+v", handed.TaskCopiesDiffer)
	}
	project := h.read(h.projectFile())
	if !strings.Contains(project, "- [x] write the docs") {
		t.Fatalf("the fork's tick did not reach the project:\n%s", project)
	}
	if !strings.Contains(project, "rank: 7\n") || strings.Contains(project, "rank: 1\n") {
		t.Fatalf("the hand-back replaced the project's rank with the fork's:\n%s", project)
	}
	h.edit(h.projectFile(), "rank: 7", "rank: 9")
	h.clearHostWait(h.projectFile())
	if resumed := h.resume(); resumed.ProjectTaskCopied {
		t.Fatal("a rank change was copied into the fork as a text edit")
	}
}

// The rank line is the project's in every form a reordering leaves it: set where the fork's copy
// has none, and removed where the copy still has one.
func TestHandBackKeepsTheProjectsRankLine(t *testing.T) {
	t.Run("set in the project", func(t *testing.T) {
		h := newTaskHandoff(t)
		h.edit(h.forkFile(), "rank: 1\n", "")
		h.edit(h.forkFile(), "- [ ] write the docs", "- [x] write the docs")
		h.accept()
		if project := h.read(h.projectFile()); !strings.Contains(project, "rank: 1\n") || !strings.Contains(project, "- [x] write the docs") {
			t.Fatalf("project task.md after the hand-back:\n%s", project)
		}
	})
	t.Run("removed in the project", func(t *testing.T) {
		h := newTaskHandoff(t)
		h.edit(h.projectFile(), "rank: 1\n", "")
		h.edit(h.forkFile(), "- [ ] write the docs", "- [x] write the docs")
		h.accept()
		if project := h.read(h.projectFile()); strings.Contains(project, "rank:") || !strings.Contains(project, "- [x] write the docs") {
			t.Fatalf("project task.md after the hand-back:\n%s", project)
		}
	})
	t.Run("finished and landed", func(t *testing.T) {
		h := newTaskHandoff(t)
		h.edit(h.projectFile(), "rank: 1", "rank: 7")
		h.finish()
		if project := h.read(h.projectFile()); !strings.Contains(project, "rank: 7\n") || !strings.Contains(project, "- [x] write the docs") {
			t.Fatalf("project task.md of the finished task:\n%s", project)
		}
		candidate := h.review()
		h.edit(h.projectFile(), "rank: 7", "rank: 3") // reordered again while the task waits for its merge
		if err := CheckForkCandidateTaskFiles(h.repo, candidate); err != nil {
			t.Fatal(err)
		}
		if err := FinalizeForkCandidateTask(h.repo, candidate, candidate.Assignments[0]); err != nil {
			t.Fatal(err)
		}
		if landed := h.read(h.projectFile()); !strings.Contains(landed, "rank: 3\n") || strings.Contains(landed, "rank: 1\n") {
			t.Fatalf("landed task.md:\n%s", landed)
		}
	})
}

// An assignment paused by a Coop that recorded no text digest: the accepted copy is unchanged, so
// the project's edit is still known to be the newer text.
func TestProjectTaskEditReachesAForkPausedWithoutATextDigest(t *testing.T) {
	h := newTaskHandoff(t)
	h.pauseForHost("fetch the npm packages")
	if _, err := UpdateForkTaskAssignment(h.root, "host", h.owner, func(owner *ForkTaskOwner) error {
		owner.TaskTextDigest = ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.edit(h.projectFile(), "**Approach:** download the packages.", hostApproach)
	h.clearHostWait(h.projectFile())
	if resumed := h.resume(); !resumed.ProjectTaskCopied {
		t.Fatal("the project's text was not copied")
	}
	if fork := h.read(h.forkFile()); !strings.Contains(fork, hostApproach) || strings.Contains(fork, needsHostField) {
		t.Fatalf("fork copy after the resume:\n%s", fork)
	}
	record, _, err := ReadTaskOwnerRecord(h.root, "host")
	if err != nil || record.Fork.TaskTextDigest != taskTextDigest([]byte(h.read(h.projectFile()))) {
		t.Fatalf("recorded text digest = %q, %v", record.Fork.TaskTextDigest, err)
	}
}

// A finished task's task.md is the fork's when no person edited the project's: its ticked checklist
// is what the completion was checked against.
func TestFinishedForkTaskTakesTheForkTaskFile(t *testing.T) {
	h := newTaskHandoff(t)
	if handed := h.finish(); handed.TaskCopiesDiffer != nil {
		t.Fatalf("hand-back of an unedited task named two files: %+v", handed.TaskCopiesDiffer)
	}
	if project, fork := h.read(h.projectFile()), h.read(h.forkFile()); project != fork {
		t.Fatalf("project task.md of the finished task:\n%s\nwant the fork's:\n%s", project, fork)
	}
	candidate := h.review()
	if err := CheckForkCandidateTaskFiles(h.repo, candidate); err != nil {
		t.Fatal(err)
	}
	if err := FinalizeForkCandidateTask(h.repo, candidate, candidate.Assignments[0]); err != nil {
		t.Fatal(err)
	}
	if landed := h.read(h.projectFile()); !strings.Contains(landed, "- [x] write the docs") || !strings.Contains(landed, "**Approach:** download the packages.") {
		t.Fatalf("landed task.md:\n%s", landed)
	}
}

// A person edits the project's task.md while the fork's finished task waits for its merge. The
// merge replaced that file with the fork's copy. An edit that leaves the checklist as the fork
// finished it now lands with the task.
func TestLandKeepsATaskEditMadeDuringReview(t *testing.T) {
	h := newTaskHandoff(t)
	h.finish()
	candidate := h.review()
	h.edit(h.projectFile(), "**Approach:** download the packages.", hostApproach)
	if err := CheckForkCandidateTaskFiles(h.repo, candidate); err != nil {
		t.Fatal(err)
	}
	finalize := func() {
		t.Helper()
		if err := FinalizeForkCandidateTask(h.repo, candidate, candidate.Assignments[0]); err != nil {
			t.Fatal(err)
		}
		landed, ok := mustCurrentTask(t, h.root, "host")
		if !ok || landed.State != StateDone {
			t.Fatalf("landed task = %+v, ok=%v", landed, ok)
		}
		if text := h.read(h.projectFile()); !strings.Contains(text, hostApproach) || !strings.Contains(text, "- [x] write the docs") {
			t.Fatalf("landed task.md lost the person's edit or the fork's tick:\n%s", text)
		}
	}
	finalize()
	finalize() // a land replayed after a crash decides the same, with the owner record gone
}

// The edit changed the checklist: the landed file would no longer show what the completion was
// checked against, and the fork's copy cannot change after its review. The land stops before
// anything lands, names both files, and changes neither; it goes on once the project's checklist is
// the fork's again, with the person's other text kept.
func TestLandStopsOnAChecklistEditedDuringReview(t *testing.T) {
	for name, edit := range map[string][2]string{
		"unticked":      {"- [x] write the docs", "- [ ] write the docs"},
		"reworded":      {"- [x] write the docs", "- [x] write the handbook"},
		"subtask added": {"- [x] write the docs", "- [x] write the docs\n- [ ] translate them"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newTaskHandoff(t)
			h.finish()
			candidate := h.review()
			h.edit(h.projectFile(), "**Approach:** download the packages.", hostApproach)
			h.edit(h.projectFile(), edit[0], edit[1])
			project, fork := h.projectFile(), h.forkFile()
			before, forkBefore := h.read(project), h.read(fork)
			var differs *TaskChecklistDiffersError
			err := CheckForkCandidateTaskFiles(h.repo, candidate)
			if !errors.As(err, &differs) || differs.Project != project || differs.Fork != fork ||
				!strings.Contains(err.Error(), project) || !strings.Contains(err.Error(), fork) {
				t.Fatalf("land check = %v; want a TaskChecklistDiffersError naming %s and %s", err, project, fork)
			}
			// An edit made after the check meets the same rule where the task file is written.
			if err := FinalizeForkCandidateTask(h.repo, candidate, candidate.Assignments[0]); !errors.As(err, &differs) {
				t.Fatalf("finalize = %v; want a TaskChecklistDiffersError", err)
			}
			if current, _ := mustCurrentTask(t, h.root, "host"); current.State == StateDone {
				t.Fatal("the task landed over a changed checklist")
			}
			if h.read(project) != before || h.read(fork) != forkBefore {
				t.Fatalf("the stop changed a file:\nproject:\n%s\nfork:\n%s", h.read(project), h.read(fork))
			}
			h.edit(project, edit[1], edit[0])
			if err := CheckForkCandidateTaskFiles(h.repo, candidate); err != nil {
				t.Fatal(err)
			}
			if err := FinalizeForkCandidateTask(h.repo, candidate, candidate.Assignments[0]); err != nil {
				t.Fatal(err)
			}
			if landed := h.read(h.projectFile()); !strings.Contains(landed, hostApproach) || !strings.Contains(landed, "- [x] write the docs") {
				t.Fatalf("landed task.md:\n%s", landed)
			}
		})
	}
}

// A person edits the project's task.md while the fork's agent still works, and the agent finishes.
// The hand-back of the finished task replaced the project's file. It now keeps the person's text
// and names both files, since the project's checklist is not the one the fork ticked; the fork's
// copy stays what the completion is checked against, and the land waits for the project's checklist.
func TestFinishedForkTaskKeepsATaskEditMadeWhileTheForkWorked(t *testing.T) {
	h := newTaskHandoff(t)
	h.edit(h.projectFile(), "**Approach:** download the packages.", hostApproach)
	handed := h.finish()
	project, fork := h.projectFile(), h.forkFile()
	if text := h.read(project); !strings.Contains(text, hostApproach) {
		t.Fatalf("the hand-back of the finished task dropped the person's edit:\n%s", text)
	}
	if d := handed.TaskCopiesDiffer; d == nil || d.ID != "host" || d.Project != project || d.Fork != fork {
		t.Fatalf("hand-back named %+v; want the project's %s and the fork's %s", d, project, fork)
	}
	candidate := h.review() // the review reads the fork's copy, whose checklist is ticked
	var differs *TaskChecklistDiffersError
	if err := CheckForkCandidateTaskFiles(h.repo, candidate); !errors.As(err, &differs) {
		t.Fatalf("land check = %v; want a TaskChecklistDiffersError", err)
	}
	h.edit(project, "- [ ] write the docs", "- [x] write the docs")
	if err := CheckForkCandidateTaskFiles(h.repo, candidate); err != nil {
		t.Fatal(err)
	}
	if err := FinalizeForkCandidateTask(h.repo, candidate, candidate.Assignments[0]); err != nil {
		t.Fatal(err)
	}
	if landed := h.read(h.projectFile()); !strings.Contains(landed, hostApproach) || !strings.Contains(landed, "- [x] write the docs") {
		t.Fatalf("landed task.md:\n%s", landed)
	}
}

// A person who sends feedback to a stopped fork writes nothing in either task.md: Coop writes the
// round into both. coop fork stop pauses a task at work without a hand-back, so the fork's copy may
// hold lines of the agent that the project's file lacks. The round must not make the two files read
// as changed by a person and by the agent, which would stop the fork's next pass.
func TestFeedbackToAStoppedForkDoesNotStopItsResume(t *testing.T) {
	for name, agentEdited := range map[string]bool{"the copy as assigned": false, "the copy the agent edited": true} {
		t.Run(name, func(t *testing.T) {
			h := newTaskHandoff(t)
			if agentEdited {
				h.edit(h.forkFile(), "download the packages.", "download the packages from the mirror.")
			}
			if _, err := PauseForkAssignments(h.repo, h.request.Fork); err != nil {
				t.Fatal(err)
			}
			if sent, err := AddFeedbackToForkTask(h.repo, h.request.Fork, "Use the header.", nil, time.Now()); err != nil || sent.Round != 1 {
				t.Fatalf("feedback = %+v, %v", sent, err)
			}
			for _, path := range []string{h.projectFile(), h.forkFile()} {
				if !strings.Contains(h.read(path), "> Use the header.") {
					t.Fatalf("%s lacks the round:\n%s", path, h.read(path))
				}
			}

			a, err := AssignForkTask([]string{h.root}, h.request)
			if err != nil || a.Outcome != ForkAssignmentSelected || a.ProjectTaskCopied {
				t.Fatalf("resume after the feedback = %+v, %v; want the task, with the fork's copy left as it is", a, err)
			}
			if err := a.Lease.Release(); err != nil {
				t.Fatal(err)
			}
			if handed := h.pauseForHost("fetch the npm packages"); handed.TaskCopiesDiffer != nil {
				t.Fatalf("the hand-back named two changed files: %+v", handed.TaskCopiesDiffer)
			}
			project := h.read(h.projectFile())
			if !strings.Contains(project, "> Use the header.") || agentEdited != strings.Contains(project, "from the mirror") {
				t.Fatalf("project task.md after the hand-back:\n%s", project)
			}
		})
	}
}

// What a person did before the feedback still holds after it. The fork's copy takes an edit made in
// the project's file alone, and loses the needs_host line the person removed there: the round Coop
// wrote into both files is no change of the fork's.
func TestFeedbackToAStoppedForkKeepsAProjectOnlyEditAndAClearedHostWait(t *testing.T) {
	h := newTaskHandoff(t)
	h.pauseForHost("fetch the npm packages")
	h.edit(h.projectFile(), "**Approach:** download the packages.", hostApproach)
	h.clearHostWait(h.projectFile())
	if _, err := AddFeedbackToForkTask(h.repo, h.request.Fork, "Use the header.", nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if resumed := h.resume(); !resumed.ProjectTaskCopied {
		t.Fatal("the resume did not copy the project's task.md")
	}
	fork := h.read(h.forkFile())
	if !strings.Contains(fork, hostApproach) || strings.Count(fork, "### Round 1, ") != 1 || strings.Contains(fork, needsHostField) {
		t.Fatalf("fork copy after the resume:\n%s", fork)
	}
}

// With both files changed before the feedback, the resume still stops: the round hides no edit.
func TestFeedbackToAStoppedForkStillStopsOnTwoChangedFiles(t *testing.T) {
	h := newTaskHandoff(t)
	h.edit(h.forkFile(), "download the packages.", "download the packages from the mirror.")
	h.edit(h.projectFile(), "**Approach:** download the packages.", hostApproach)
	if _, err := PauseForkAssignments(h.repo, h.request.Fork); err != nil {
		t.Fatal(err)
	}
	if _, err := AddFeedbackToForkTask(h.repo, h.request.Fork, "Use the header.", nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	var differ *TaskCopiesDifferError
	if a, err := AssignForkTask([]string{h.root}, h.request); !errors.As(err, &differ) {
		t.Fatalf("resume = %+v, %v; want a TaskCopiesDifferError", a, err)
	}
}

// parkWithBothFilesChanged is a person editing the project's task.md while the fork's agent changes
// its copy and parks it on a question, with no hand-back yet.
func (h *taskHandoff) parkWithBothFilesChanged() {
	h.t.Helper()
	h.edit(h.projectFile(), "**Approach:** download the packages.", hostApproach)
	h.edit(h.forkFile(), "- [ ] write the docs", "- [ ] write the docs\n- [ ] publish the docs")
	projected := mustTask(h.t, h.owner.Projection, "host")
	if err := WriteDecision(projected.Dir, projected.ID, Decision{
		Question: "Which mirror?", Why: "Only the owner can choose.", Options: []string{"this", "that"}, Recommendation: "this",
	}); err != nil {
		h.t.Fatal(err)
	}
	if err := MoveTaskDir(h.owner.Projection, projected, StateBlocked); err != nil {
		h.t.Fatal(err)
	}
}

// wantBothFilesNamed checks that differ is the one hand-back of the task, naming its two task.md.
func (h *taskHandoff) wantBothFilesNamed(differ []ProjectionResult, state string) {
	h.t.Helper()
	if len(differ) != 1 || differ[0].State != state || differ[0].TaskCopiesDiffer == nil {
		h.t.Fatalf("hand-backs that name two files = %+v; want one, %s", differ, state)
	}
	if d := differ[0].TaskCopiesDiffer; d.ID != "host" || d.Project != h.projectFile() || d.Fork != h.forkFile() {
		h.t.Fatalf("hand-back named %+v; want the project's %s and the fork's %s", d, h.projectFile(), h.forkFile())
	}
	if text := h.read(h.projectFile()); !strings.Contains(text, hostApproach) {
		h.t.Fatalf("the hand-back dropped the person's edit:\n%s", text)
	}
}

// coop fork stop hands back a copy its worker had just parked on a question. With both task.md
// files changed that hand-back keeps the project's file, and it returned nothing to print.
func TestForkStopReturnsBothTaskFilesOfAParkedCopy(t *testing.T) {
	h := newTaskHandoff(t)
	h.parkWithBothFilesChanged()
	differ, err := PauseForkAssignments(h.repo, h.request.Fork)
	if err != nil {
		t.Fatal(err)
	}
	h.wantBothFilesNamed(differ, StateBlocked)
	if differ, err = PauseForkAssignments(h.repo, h.request.Fork); err != nil || len(differ) != 0 {
		t.Fatalf("a second stop handed back again: %+v, %v", differ, err)
	}
}

// A blocked hand-back that stopped after its owner record took the blocking phase is finished by the
// fork's next pass. The paths are returned from that pass, the only one that makes this hand-back.
func TestBlockedRecoveryReturnsBothTaskFiles(t *testing.T) {
	h := newTaskHandoff(t)
	h.parkWithBothFilesChanged()
	parked, err := ValidateForkProjection(h.repo, h.root, "host", h.owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateForkTaskAssignment(h.root, "host", h.owner, func(next *ForkTaskOwner) error {
		next.Phase, next.ProjectionDigest = ForkAssignmentBlocking, parked.Digest
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a, err := AssignForkTask([]string{h.root}, h.request)
	if err != nil || a.Outcome == ForkAssignmentSelected {
		t.Fatalf("pass after the stopped hand-back = %+v, %v; want no task", a, err)
	}
	h.wantBothFilesNamed(a.TaskCopiesDiffer, StateBlocked)
	if a, err = AssignForkTask([]string{h.root}, h.request); err != nil || len(a.TaskCopiesDiffer) != 0 {
		t.Fatalf("the next pass handed back again: %+v, %v", a, err)
	}
}

func TestForkTaskFilesNamesOnlyTheCurrentAssignmentCopy(t *testing.T) {
	h := newTaskHandoff(t)
	project, fork, err := ForkTaskFiles(h.repo, h.root, "host")
	if err != nil || project != h.projectFile() || fork != h.forkFile() {
		t.Fatalf("files = %q, %q, %v", project, fork, err)
	}
	if !strings.Contains(fork, filepath.Join(".coop", "task-executions")) {
		t.Fatalf("fork copy %q is not the assignment's folder", fork)
	}
	// A copy another assignment left is not this task's copy.
	manifest := filepath.Join(h.owner.Projection, ProjectionManifestFile)
	h.edit(manifest, h.owner.AssignmentID, strings.Repeat("0", len(h.owner.AssignmentID)))
	if project, fork, err = ForkTaskFiles(h.repo, h.root, "host"); err == nil || project != h.projectFile() || fork != "" {
		t.Fatalf("stale copy: files = %q, %q, %v", project, fork, err)
	}
	if err := os.RemoveAll(h.owner.Projection); err != nil {
		t.Fatal(err)
	}
	if project, fork, err = ForkTaskFiles(h.repo, h.root, "host"); err == nil || project != h.projectFile() || fork != "" {
		t.Fatalf("missing copy: files = %q, %q, %v", project, fork, err)
	}
	// A task no fork holds has one file.
	free := taskForLease(t, h.root, StateTodo, "free")
	if project, fork, err = ForkTaskFiles(h.repo, h.root, "free"); err == nil || project != filepath.Join(free.Dir, "task.md") || fork != "" {
		t.Fatalf("unassigned task: files = %q, %q, %v", project, fork, err)
	}
	if _, _, err = ForkTaskFiles(h.repo, h.root, "absent"); err == nil {
		t.Fatal("an absent task has no files")
	}
}
