package tasks

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A box can swap a checked projection folder for a FIFO before the walk opens it. The walk then
// fails at once instead of waiting on the FIFO while it holds the host's locks.
func TestProjectionWalkDoesNotWaitOnASwappedInFIFO(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "artifacts"), 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	done := make(chan error, 1)
	go func() {
		done <- walkOpenedProjectionRoot(root, func(rel string, _ *os.Root, _ string, _ os.FileInfo) error {
			if rel != "artifacts" {
				return nil
			}
			path := filepath.Join(dir, "artifacts")
			if err := os.Remove(path); err != nil {
				return err
			}
			return syscall.Mkfifo(path, 0o644)
		})
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("walk opened a FIFO as a folder")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("walk waited on the swapped-in FIFO")
	}
}

// A projection holding a top-level name the sync does not carry is refused before anything is
// written, so the canonical folder is never left half-updated.
func TestSyncProjectionTreeRefusesBeforeWriting(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	for name, body := range map[string]string{
		"artifacts/report.txt": "new evidence\n",
		"decision.md":          "# Decision\n",
		"gate.log":             "a stray log\n",
	} {
		path := filepath.Join(src, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	shown := filepath.Join("/fork", "tasks", StateInProgress, "task")
	err := syncProjectionTree(src, dst, shown, false, false)
	if err == nil || !strings.Contains(err.Error(), filepath.Join(shown, "gate.log")) ||
		!strings.Contains(err.Error(), "move it into artifacts/ or delete it") {
		t.Fatalf("syncProjectionTree = %v, want gate.log refused by its full path with the fix", err)
	}
	if entries, err := os.ReadDir(dst); err != nil || len(entries) != 0 {
		t.Fatalf("refused sync wrote into the canonical folder: %v, %v", entries, err)
	}
}

// A symbolic link in the fork's copy is refused wherever the sync meets it, at the top level before
// anything is written and below it too, and the refusal says where such a tree belongs. A worker's
// virtual environment in the task's tmp/ stopped a fork with only the link's name (2026-12-13).
func TestSyncProjectionTreeRefusesASymbolicLinkWithTheWayOn(t *testing.T) {
	const wayOn = "a task folder cannot hold symbolic links; move it outside the task folder (for example /tmp), then run the fork again"
	shown := filepath.Join("/fork", "tasks", StateInProgress, "task")
	for name, link := range map[string]string{
		"at the top level": "spec.md",
		"below tmp/":       filepath.Join("tmp", "venv", "bin", "python"),
	} {
		t.Run(name, func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			path := filepath.Join(src, link)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("/usr/bin/python3", path); err != nil {
				t.Fatal(err)
			}
			err := syncProjectionTree(src, dst, shown, false, false)
			if err == nil || !strings.Contains(err.Error(), "contains symlink") || !strings.Contains(err.Error(), filepath.Base(link)) ||
				!strings.Contains(err.Error(), wayOn) {
				t.Fatalf("syncProjectionTree = %v, want the link refused by name with the way on", err)
			}
			if _, err := os.Lstat(filepath.Join(dst, link)); err == nil {
				t.Fatal("the refused link was copied into the canonical folder")
			}
		})
	}
}

// A person's note reaches only the project's log.md while a fork holds the task: here an answer
// changed in coop tasks decisions -i after the unblock. The fork's hand-back copied the fork's log
// over the project's and dropped the note.
func TestForkHandBackKeepsANoteOnlyTheProjectsLogHas(t *testing.T) {
	clockAt(t, time.Now())
	const first, second = "Retry after verifying the marker.", "Retry twice, then stop."
	repo, root, assignment := acceptedForkDecision(t, "log-note", false)
	if code, err := tasksFolderUnblock(repo, root, []string{"assigned", first}); code != 0 || err != nil {
		t.Fatalf("tasks unblock = (%d, %v)", code, err)
	}
	canonical, _ := mustCurrentTask(t, root, "assigned")
	// The end of the task's blocked period is the project's own note too: the fork never moved it.
	unblocked := ""
	for _, line := range strings.Split(readFileString(filepath.Join(canonical.Dir, "log.md")), "\n") {
		if strings.HasPrefix(line, "- "+unblockedAtNote) {
			unblocked = line + "\n"
		}
	}
	if unblocked == "" {
		t.Fatalf("the unblock noted no end of the blocked period:\n%s", readFileString(filepath.Join(canonical.Dir, "log.md")))
	}
	var out bytes.Buffer
	if code, err := runDecisionBrowser(repo, decisionRefs(root, "", []Item{canonical}), strings.NewReader(second+"\n"), &out); code != 0 || err != nil {
		t.Fatalf("decision browser = (%d, %v)", code, err)
	}
	changed := "- " + changedAnswer + second + "\n"
	if log := readFileString(filepath.Join(canonical.Dir, "log.md")); strings.Count(log, changed) != 1 {
		t.Fatalf("project log before the hand-back:\n%s\nwant one %q line", log, changed)
	}
	unblock := taskLogNote(transitionNote(StateBlocked, StateTodo))
	clockAt(t, clock().Add(time.Minute))
	resumed := selectResumedForkDecisionAfterUnblock(t, repo, root, assignment)
	if err := PrepareForkProjectionForRun(repo, root, "assigned", resumed.Owner); err != nil {
		t.Fatal(err)
	}
	projected, _ := mustCurrentTask(t, resumed.Owner.Projection, "assigned")
	if err := AppendTaskLogEntry(projected.Dir, "Retried the write twice."); err != nil {
		t.Fatal(err)
	}
	forkLog := readFileString(filepath.Join(projected.Dir, "log.md"))
	if strings.Contains(forkLog, changed) {
		t.Fatalf("the fork's log already holds the project's note:\n%s", forkLog)
	}
	want := forkLog + unblock + "\n" + unblocked + "\n" + changed + taskLogNote(transitionNote(StateTodo, StateInProgress))
	// Twice: a fork hands its task back after every pass, and the note stays, once.
	for range 2 {
		if _, err := AcceptForkProjection(repo, root, "assigned", resumed.Owner); err != nil {
			t.Fatal(err)
		}
		canonical, _ = mustCurrentTask(t, root, "assigned")
		if readFileString(filepath.Join(canonical.Dir, "log.md")) != want {
			t.Fatalf("project log after the hand-back:\n%s\nwant the fork's log, then the project's own notes:\n%s", readFileString(filepath.Join(canonical.Dir, "log.md")), want)
		}
		// The fork's copy noted the block, the project the unblock: one period, ended.
		if periods := blockedPeriods(readFileString(filepath.Join(canonical.Dir, "log.md"))); len(periods) != 1 || periods[0].Until.IsZero() {
			t.Fatalf("blocked periods after the hand-back = %+v, want one that ended", periods)
		}
	}
}

// Landing copies the fork's log.md once more, over a project log that may have gained a note while
// the reviewed work waited for its merge.
func TestForkLandingKeepsANoteOnlyTheProjectsLogHas(t *testing.T) {
	clockAt(t, time.Now())
	const note = "Answer changed: Keep the marker."
	root := filepath.Join(t.TempDir(), "tasks")
	taskWithCompletedChecklist(t, root, StateTodo, "land-me")
	repo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, repo, "log-land")
	assignment, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
		BaselineHead: strings.Repeat("a", 40), LeaseOwner: testLeaseOwner(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	projected, _ := mustCurrentTask(t, assignment.Owner.Projection, "land-me")
	if err := AppendTaskLogEntry(projected.Dir, "Implemented and tested the change."); err != nil {
		t.Fatal(err)
	}
	forkLog := readFileString(filepath.Join(projected.Dir, "log.md"))
	if err := MoveTaskDir(assignment.Owner.Projection, projected, StateDone); err != nil {
		t.Fatal(err)
	}
	if _, err := AcceptForkProjection(repo, root, "land-me", assignment.Owner); err != nil {
		t.Fatal(err)
	}
	candidate, published, err := reviewAndPublishForkCandidate(t, repo, identity, strings.Repeat("b", 40), strings.Repeat("c", 40))
	if err != nil || !published {
		t.Fatalf("publish candidate = %+v, %v, %v", candidate, published, err)
	}
	canonical, _ := mustCurrentTask(t, root, "land-me")
	if err := AppendTaskLogStrict(canonical.Dir, note); err != nil {
		t.Fatal(err)
	}
	if err := FinalizeForkCandidateTask(repo, candidate, candidate.Assignments[0]); err != nil {
		t.Fatal(err)
	}
	landed, ok := mustCurrentTask(t, root, "land-me")
	if !ok || landed.State != StateDone {
		t.Fatalf("landed task = %+v, ok=%v", landed, ok)
	}
	done := taskLogNote(transitionNote(StateInProgress, StateDone))
	want := forkLog + done + taskLogNote(note) + done
	if log := readFileString(filepath.Join(landed.Dir, "log.md")); log != want {
		t.Fatalf("landed log:\n%s\nwant both completions and the project's own note:\n%s", log, want)
	}
}

// A fork's task whose state.md lacks the four fields is rewritten in the project when its copy is
// accepted, and again when it lands: both times the project gets the fork's own state.md. The first
// rewrite quotes the old text in the project's log.md only. Landing copies the fork's log over it,
// keeps that note with its quoted lines, and the second rewrite finds the lines quoted and adds no
// note.
//
// The fork's log can hold such a note of its own: a completion that was interrupted is sent back in
// the fork, where its state.md is rewritten. Both notes open with the same sentence, and landing
// keeps the project's by the lines it quotes.
func TestForkLandingQuotesARewrittenStateRecordOnce(t *testing.T) {
	clockAt(t, time.Now())
	const answer = "Answer changed: Keep the marker."
	for name, tc := range map[string]struct {
		interrupted string   // the state.md of a completion that was interrupted in the fork, if any
		quoted      []string // what the project's note quotes of the state.md that lands
	}{
		"the project's log alone holds a note": {
			quoted: []string{"Implemented the change.", "## Left over", "- nothing"},
		},
		"the fork's log holds a note of its own": {
			interrupted: "Implemented the change.\n\nNot tested yet.\n",
			quoted:      []string{"## Left over", "- nothing"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "tasks")
			taskWithCompletedChecklist(t, root, StateTodo, "land-me")
			repo := filepath.Join(t.TempDir(), "project")
			workspace, identity := testAssignmentFork(t, repo, "state-land")
			assignment, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
				AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
				BaselineHead: strings.Repeat("a", 40), LeaseOwner: testLeaseOwner(),
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := assignment.Lease.Release(); err != nil {
				t.Fatal(err)
			}
			projected, _ := mustCurrentTask(t, assignment.Owner.Projection, "land-me")
			if tc.interrupted != "" {
				writeTaskFile(t, filepath.Join(projected.Dir, "state.md"), tc.interrupted)
				if err := MoveTaskDir(assignment.Owner.Projection, projected, StateDone); err != nil {
					t.Fatal(err)
				}
				if err := PrepareForkProjectionForRun(repo, root, "land-me", assignment.Owner); err != nil {
					t.Fatal(err)
				}
				projected, _ = mustCurrentTask(t, assignment.Owner.Projection, "land-me")
				own := stateRewriteLogNote("Implemented the change.", "Not tested yet.")
				if log := readFileString(filepath.Join(projected.Dir, "log.md")); !strings.HasSuffix(log, own) {
					t.Fatalf("the fork's log after its interrupted completion:\n%s\nwant it to end with the fork's own note:\n%s", log, own)
				}
			}
			writeTaskFile(t, filepath.Join(projected.Dir, "state.md"), "Implemented the change.\n\n## Left over\n- nothing\n")
			if err := AppendTaskLogEntry(projected.Dir, "Implemented and tested the change."); err != nil {
				t.Fatal(err)
			}
			forkLog := readFileString(filepath.Join(projected.Dir, "log.md"))
			done := taskLogNote(transitionNote(StateInProgress, StateDone))
			want := forkLog + done + stateRewriteLogNote(tc.quoted...)
			if err := MoveTaskDir(assignment.Owner.Projection, projected, StateDone); err != nil {
				t.Fatal(err)
			}
			if _, err := AcceptForkProjection(repo, root, "land-me", assignment.Owner); err != nil {
				t.Fatal(err)
			}
			canonical, _ := mustCurrentTask(t, root, "land-me")
			if log := readFileString(filepath.Join(canonical.Dir, "log.md")); log != want {
				t.Fatalf("project log after the hand-back:\n%s\nwant the fork's log, then the old state.md quoted:\n%s", log, want)
			}
			candidate, published, err := reviewAndPublishForkCandidate(t, repo, identity, strings.Repeat("b", 40), strings.Repeat("c", 40))
			if err != nil || !published {
				t.Fatalf("publish candidate = %+v, %v, %v", candidate, published, err)
			}
			// A later note shows whether landing kept the first one. A note landing dropped is quoted
			// again by the second rewrite, and then it comes after this one.
			if err := AppendTaskLogStrict(canonical.Dir, answer); err != nil {
				t.Fatal(err)
			}
			want += taskLogNote(answer) + done
			if err := FinalizeForkCandidateTask(repo, candidate, candidate.Assignments[0]); err != nil {
				t.Fatal(err)
			}
			landed, ok := mustCurrentTask(t, root, "land-me")
			if !ok || landed.State != StateDone {
				t.Fatalf("landed task = %+v, ok=%v", landed, ok)
			}
			if log := readFileString(filepath.Join(landed.Dir, "log.md")); log != want {
				t.Fatalf("landed log:\n%s\nwant the old state.md quoted once, where the hand-back put it:\n%s", log, want)
			}
			if fields, err := ReadTaskState(landed.Dir); err != nil || fields.Status != "complete" {
				t.Fatalf("landed state.md = %+v, %v", fields, err)
			}
		})
	}
}

// A hand-back keeps the notes Coop wrote only into the project's log.md, after the fork's own lines.
// Nothing to keep leaves the fork's copy as the plain copy left it.
func TestSyncProjectionTreeKeepsTheProjectsOwnLogLines(t *testing.T) {
	const given = "# Log — task\n\n- Claimed by a worker.\n"
	const forkWork = "\n## Pass 2\n\n- Retried the write.\n"
	nearLimit := given + strings.Repeat("- a long entry the fork wrote\n", taskMetadataFileLimit/30)
	nearLimit = nearLimit[:taskMetadataFileLimit-8] + "\n"
	for name, tc := range map[string]struct{ project, fork, want string }{ // "" is no log.md
		"both gained lines": {
			project: given + "\n- Answer changed: Use B.\n",
			fork:    given + forkWork,
			want:    given + forkWork + "\n- Answer changed: Use B.\n",
		},
		"a note in both logs appears once": {
			project: given + "\n- Answer changed: Use B.\n\n- Unblocked: Use B.\n",
			fork:    given + "\n- Unblocked: Use B.\n" + forkWork,
			want:    given + "\n- Unblocked: Use B.\n" + forkWork + "\n- Answer changed: Use B.\n",
		},
		"each kept note is written as an appended one": {
			project: given + "\n- Answer changed: Use B.\n- Answer changed: Use C.\n",
			fork:    given + forkWork,
			want:    given + forkWork + "\n- Answer changed: Use B.\n\n- Answer changed: Use C.\n",
		},
		"the fork's log has no final newline": {
			project: given + "\n- Answer changed: Use B.\n",
			fork:    given + "\n- Retried the write.",
			want:    given + "\n- Retried the write.\n- Answer changed: Use B.\n",
		},
		"the project's log is unchanged since the fork took the task": {
			project: given,
			fork:    given + forkWork,
			want:    given + forkWork,
		},
		"the project's log ends in the middle of a line the fork went on with": {
			project: given + "\n- Retried",
			fork:    given + "\n- Retried the write.\n",
			want:    given + "\n- Retried the write.\n",
		},
		// Nothing records which side changed a line, so only Coop's own notes are kept: an entry the
		// fork's agent reworded or removed stays as the fork left it, and so does a hand edit.
		"an entry the fork reworded does not come back": {
			project: given + "\n## Pass 1\n\n- Tried the write, which failed.\n- go test: ok, 12s\n",
			fork:    given + "\n## Pass 1\n\n- Tried the write.\n" + forkWork,
			want:    given + "\n## Pass 1\n\n- Tried the write.\n" + forkWork,
		},
		"a hand edit to the project's log is not kept": {
			project: given + "\n- Answer changed: Use B.\n\nChecked the marker by hand.\n\n- It was stale.\n",
			fork:    given + forkWork,
			want:    given + forkWork + "\n- Answer changed: Use B.\n",
		},
		// The old text of a state.md Coop rewrote is quoted under its note and goes with it.
		"a rewritten state.md's note keeps the lines it quotes": {
			project: given + stateRewriteLogNote("Released 1.4.0.", "- announce it") + "\n- Answer changed: Use B.\n",
			fork:    given + forkWork,
			want:    given + forkWork + stateRewriteLogNote("Released 1.4.0.", "- announce it") + "\n- Answer changed: Use B.\n",
		},
		"a rewritten state.md's note the fork holds is not repeated": {
			project: given + stateRewriteLogNote("Released 1.4.0.", "- announce it"),
			fork:    given + stateRewriteLogNote("Released 1.4.0.", "- announce it") + forkWork,
			want:    given + stateRewriteLogNote("Released 1.4.0.", "- announce it") + forkWork,
		},
		"lines quoted under another note are not kept": {
			project: given + "\n- Answer changed: Use B.\n  > typed in by hand\n",
			fork:    given + forkWork,
			want:    given + forkWork + "\n- Answer changed: Use B.\n",
		},
		// Every such note opens with the same sentence, so the lines it quotes say whose it is. A
		// hand-back that went by the first line dropped the project's note when the fork's log held any.
		"a rewritten state.md's note is kept beside the fork's own, which quotes other lines": {
			project: given + stateRewriteLogNote("Released 1.4.0.", "- announce it"),
			fork:    given + stateRewriteLogNote("Tagged 1.4.0.") + forkWork,
			want:    given + stateRewriteLogNote("Tagged 1.4.0.") + forkWork + stateRewriteLogNote("Released 1.4.0.", "- announce it"),
		},
		"a line the fork's own note quotes is not quoted again": {
			project: given + stateRewriteLogNote("Released 1.4.0.", "Tagged 1.4.0.", "- announce it"),
			fork:    given + stateRewriteLogNote("Tagged 1.4.0.", "CI is green.") + forkWork,
			want:    given + stateRewriteLogNote("Tagged 1.4.0.", "CI is green.") + forkWork + stateRewriteLogNote("Released 1.4.0.", "- announce it"),
		},
		"a line the fork's agent quoted in an entry does not stand in for the note's": {
			project: given + stateRewriteLogNote("Released 1.4.0."),
			fork:    given + forkWork + "  > Released 1.4.0.\n",
			want:    given + forkWork + "  > Released 1.4.0.\n" + stateRewriteLogNote("Released 1.4.0."),
		},
		"a note that only counts the old lines is kept by its own line": {
			project: given + stateRewriteLogLine("log.md has no room for 2 old lines.") + stateRewriteLogLine("log.md has no room for 3 old lines."),
			fork:    given + stateRewriteLogLine("log.md has no room for 2 old lines.") + forkWork,
			want:    given + stateRewriteLogLine("log.md has no room for 2 old lines.") + forkWork + stateRewriteLogLine("log.md has no room for 3 old lines."),
		},
		// The one line that does come back: a note of Coop's that the fork's agent took out.
		"a co:op note the fork removed comes back after the fork's own": {
			project: given,
			fork:    "# Log — task\n" + forkWork,
			want:    "# Log — task\n" + forkWork + "\n- Claimed by a worker.\n",
		},
		"the project has no log": {
			fork: given + forkWork,
			want: given + forkWork,
		},
		"the fork's copy has no log": {
			project: given + "\n- Answer changed: Use B.\n",
			want:    given + "\n- Answer changed: Use B.\n",
		},
		"neither has a log": {},
		// A hand-back does not fail over a note: these two logs are copied as they always were.
		"the kept lines would pass the task file limit": {
			project: given + "\n- Answer changed: Use B.\n",
			fork:    nearLimit,
			want:    nearLimit,
		},
		"the fork's log is past the task file limit": {
			project: given + "\n- Answer changed: Use B.\n",
			fork:    nearLimit + nearLimit,
			want:    nearLimit + nearLimit,
		},
	} {
		t.Run(name, func(t *testing.T) {
			src, dst := t.TempDir(), filepath.Join(t.TempDir(), StateInProgress, "task")
			writeTaskFile(t, filepath.Join(src, "task.md"), "# Task\n")
			writeTaskFile(t, filepath.Join(dst, "task.md"), "# Task\n")
			if tc.fork != "" {
				writeTaskFile(t, filepath.Join(src, "log.md"), tc.fork)
			}
			if tc.project != "" {
				writeTaskFile(t, filepath.Join(dst, "log.md"), tc.project)
			}
			// Twice: a fork hands the same task back after every pass, and once more when it lands.
			for round := range 2 {
				if err := syncProjectionTree(src, dst, filepath.Join("/fork", "tasks", StateInProgress, "task"), false, false); err != nil {
					t.Fatal(err)
				}
				got, err := os.ReadFile(filepath.Join(dst, "log.md"))
				if tc.want == "" {
					if !os.IsNotExist(err) {
						t.Fatalf("hand-back %d left a log.md: %q, %v", round+1, got, err)
					}
					continue
				}
				if err != nil || string(got) != tc.want {
					end := func(log string) string { return log[max(0, len(log)-300):] } // two logs are megabytes long
					t.Fatalf("project log after hand-back %d is %d bytes ending %q, %v\nwant %d bytes ending %q",
						round+1, len(got), end(string(got)), err, len(tc.want), end(tc.want))
				}
			}
		})
	}
}

// A file outside the task-folder names stops a task both ways with the same rule, by its full path
// and with the fix: a project folder holding gate.log is not sent to the fork, and a fork copy holding
// one is not handed back. Once it moves into artifacts/, the task goes and comes back.
func TestAStrayTopLevelFileStopsAForkTaskBothWaysUntilMoved(t *testing.T) {
	root := filepath.Join(t.TempDir(), ".agent", "tasks")
	item := taskWithCompletedChecklist(t, root, StateTodo, "stray")
	writeTaskFile(t, filepath.Join(item.Dir, "gate.log"), "a stray log\n")
	authorityRepo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, authorityRepo, "a")
	request := ForkAssignmentRequest{
		AuthorityRepo: authorityRepo, Fork: identity, WorkspaceRoot: workspace,
		BaselineHead: strings.Repeat("a", 40), LeaseOwner: testLeaseOwner(),
	}
	_, err := AssignForkTask([]string{root}, request)
	canonical, _ := mustCurrentTask(t, root, "stray")
	if err == nil || !strings.Contains(err.Error(), filepath.Join(canonical.Dir, "gate.log")) ||
		!strings.Contains(err.Error(), "move it into artifacts/ or delete it") {
		t.Fatalf("assigning a task holding gate.log = %v, want a refusal naming %s and the fix", err, filepath.Join(canonical.Dir, "gate.log"))
	}
	moveIntoArtifacts := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, "artifacts"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(dir, "gate.log"), filepath.Join(dir, "artifacts", "gate.log")); err != nil {
			t.Fatal(err)
		}
	}
	moveIntoArtifacts(canonical.Dir)
	assignment, err := AssignForkTask([]string{root}, request)
	if err != nil || assignment.Outcome != ForkAssignmentSelected {
		t.Fatalf("assigning after the move = %+v, %v", assignment, err)
	}
	defer assignment.Lease.Release()
	projected := mustReadTaskTree(t, assignment.Owner.Projection)
	if len(projected) != 1 {
		t.Fatalf("projection = %+v, want the one task", projected)
	}
	writeTaskFile(t, filepath.Join(projected[0].Dir, "gate.log"), "the fork's own log\n")
	if err := MoveTaskDir(assignment.Owner.Projection, projected[0], StateDone); err != nil {
		t.Fatal(err)
	}
	done := filepath.Join(assignment.Owner.Projection, StateDone, "stray")
	_, err = AcceptForkProjection(authorityRepo, root, "stray", assignment.Owner)
	if err == nil || !strings.Contains(err.Error(), filepath.Join(done, "gate.log")) ||
		!strings.Contains(err.Error(), "move it into artifacts/ or delete it") {
		t.Fatalf("hand-back of a done copy holding gate.log = %v, want a refusal naming %s and the fix", err, filepath.Join(done, "gate.log"))
	}
	if _, err := os.Stat(filepath.Join(canonical.Dir, "gate.log")); !os.IsNotExist(err) {
		t.Fatalf("refused hand-back wrote gate.log into the project's folder: %v", err)
	}
	moveIntoArtifacts(done)
	if _, err := AcceptForkProjection(authorityRepo, root, "stray", assignment.Owner); err != nil {
		t.Fatalf("hand-back after the move = %v", err)
	}
	if got := readFileString(filepath.Join(canonical.Dir, "artifacts", "gate.log")); got != "the fork's own log\n" {
		t.Fatalf("handed-back artifacts/gate.log = %q", got)
	}
}
