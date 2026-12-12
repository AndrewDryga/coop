package loop

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/loopcfg"
	"github.com/AndrewDryga/coop/internal/tasks"
)

func TestNewlyFinishedReviewExcludesDeferredCompletions(t *testing.T) {
	record := func(id, cohort string) tasks.PendingReviewRecord {
		return tasks.PendingReviewRecord{
			Task: tasks.TaskInstance{Ref: tasks.TaskRef{ID: id}},
			Plan: tasks.PendingReviewPlan{CohortID: cohort},
		}
	}
	// The snapshot predates another session unblocking and completing both parked tasks.
	cohort := tasks.PendingReviewCohort{
		Plan:     tasks.PendingReviewPlan{CohortID: "old"},
		Deferred: []tasks.PendingReviewRecord{record("newer", "new")},
		Parked:   []tasks.PendingReviewRecord{record("newer-parked", "new"), record("selected-parked", "old")},
	}
	before := map[string]string{"accepted": "accepted-dir"}
	now := map[string]string{
		"accepted": "accepted-dir", "newer": "newer-dir", "concurrent": "concurrent-dir",
		"newer-parked": "newer-parked-dir", "selected-parked": "selected-parked-dir",
	}
	want := []string{"concurrent — concurrent-dir", "selected-parked — selected-parked-dir"}
	if got := newlyFinishedForReview(before, now, cohort); !reflect.DeepEqual(got, want) {
		t.Fatalf("review subjects = %v, want %v", got, want)
	}
}

func TestPendingReviewHonorsConfiguredModelsWithoutChangingAcceptance(t *testing.T) {
	plan := tasks.PendingReviewPlan{
		Signoff:       tasks.PendingReviewStage{Targets: []string{"codex:old"}, Prompt: "saved review", Writes: "tasks"},
		SignoffRounds: 3,
		VerifyEnabled: true,
		Verify:        tasks.PendingReviewStage{Targets: []string{"codex:old"}, Prompt: "saved verification", Writes: "tasks"},
	}
	for _, configured := range []bool{false, true} {
		configuredRounds := 20
		lc := loopcfg.Config{
			Signoff: loopcfg.Signoff{Prompt: "different review", Writes: loopcfg.ReviewWritesRepo, Rounds: &configuredRounds},
			Verify:  loopcfg.Verify{Enabled: false, Prompt: "different verification", Writes: loopcfg.ReviewWritesRepo},
		}
		wantModels := []string{"codex:old"}
		if configured {
			wantModels = []string{"claude:claude-opus-5/high"}
			lc.Signoff.Agent = []string{"claude:claude-opus-5/high"}
			lc.Verify.Agent = []string{"claude:claude-opus-5/high"}
		}
		applyStoredReviewPlan(&lc, plan)
		if !reflect.DeepEqual(lc.Signoff.Agent, wantModels) || !reflect.DeepEqual(lc.Verify.Agent, wantModels) {
			t.Fatalf("configured=%t: models = %v / %v, want %v", configured, lc.Signoff.Agent, lc.Verify.Agent, wantModels)
		}
		if lc.Signoff.Prompt != plan.Signoff.Prompt || lc.Signoff.Writes != loopcfg.ReviewWritesTasks || signoffRounds(&lc) != 3 ||
			!lc.Verify.Enabled || lc.Verify.Prompt != plan.Verify.Prompt || lc.Verify.Writes != loopcfg.ReviewWritesTasks {
			t.Fatalf("configured=%t: saved acceptance changed: %+v", configured, lc)
		}
		lc.Signoff.Agent[0] = "mutated"
		lc.Verify.Agent[0] = "mutated"
		if plan.Signoff.Targets[0] != "codex:old" || plan.Verify.Targets[0] != "codex:old" {
			t.Fatal("runtime selection mutated the original review plan")
		}
	}
}

func TestPendingSignoffStartRoundPreservesPersistedProgress(t *testing.T) {
	for _, tc := range []struct {
		name    string
		records []tasks.PendingReviewRecord
		want    int
		started bool
	}{
		{name: "new cohort", want: 1},
		{name: "interrupted started round", records: []tasks.PendingReviewRecord{{Phase: tasks.PendingReviewSignoff, Round: 2, RoundStarted: true}}, want: 2, started: true},
		{name: "reopened completed round", records: []tasks.PendingReviewRecord{{Phase: tasks.PendingReviewReopened, Round: 2}}, want: 3},
		{name: "highest round controls", records: []tasks.PendingReviewRecord{
			{Phase: tasks.PendingReviewSignoff, Round: 1, RoundStarted: true},
			{Phase: tasks.PendingReviewReopened, Round: 2},
		}, want: 3},
		{name: "verification only", records: []tasks.PendingReviewRecord{{Phase: tasks.PendingReviewVerify, Round: 2}}, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, started := pendingSignoffStartRound(tasks.PendingReviewCohort{Subjects: tc.records}); got != tc.want || started != tc.started {
				t.Fatalf("start round = %d, started %t; want %d, started %t", got, started, tc.want, tc.started)
			}
		})
	}
}

// A run that stopped between the parts of round 2 left the earlier parts' tasks reopened or
// accepted and the later parts' tasks started in round 2. The next run finishes round 2 before it
// works the reopened tasks, and the round's outcome counts them. Without the started subjects the
// round was finished, and its reopened tasks are worked before round 3 as always.
func TestPendingSignoffResumeFinishesARoundStoppedBetweenItsParts(t *testing.T) {
	record := func(id string, phase tasks.PendingReviewPhase, round int, started bool) tasks.PendingReviewRecord {
		return tasks.PendingReviewRecord{Task: tasks.TaskInstance{Ref: tasks.TaskRef{ID: id}}, Phase: phase, Round: round, RoundStarted: started}
	}
	earlier := []tasks.PendingReviewRecord{
		record("a-reopened-in-round-1", tasks.PendingReviewReopened, 1, false),
		record("b-reopened-by-part-1", tasks.PendingReviewReopened, 2, false),
		record("c-accepted-by-part-1", tasks.PendingReviewVerify, 2, false),
		record("d-reopened-by-part-1", tasks.PendingReviewReopened, 2, false),
	}
	stopped := tasks.PendingReviewCohort{Subjects: append(slices.Clone(earlier),
		record("e-in-part-2", tasks.PendingReviewSignoff, 2, true),
		record("f-in-part-3", tasks.PendingReviewSignoff, 2, true))}
	if round, started := pendingSignoffStartRound(stopped); round != 2 || !started {
		t.Fatalf("a round stopped between parts resumes at round %d, started %t; want round 2, started", round, started)
	}
	if got := pendingReopenedInRound(stopped, 2); !slices.Equal(got, []string{"b-reopened-by-part-1", "d-reopened-by-part-1"}) {
		t.Fatalf("the resumed round counts %v as reopened; want the two tasks its earlier parts reopened", got)
	}

	finished := tasks.PendingReviewCohort{Subjects: earlier}
	if round, started := pendingSignoffStartRound(finished); round != 3 || started {
		t.Fatalf("a finished round 2 resumes at round %d, started %t; want round 3, not started", round, started)
	}

	// A round in one part that stopped during its review: the same round, with nothing reopened.
	onePart := tasks.PendingReviewCohort{Subjects: []tasks.PendingReviewRecord{
		record("a-in-the-round", tasks.PendingReviewSignoff, 1, true),
		record("b-in-the-round", tasks.PendingReviewSignoff, 1, true),
	}}
	if round, started := pendingSignoffStartRound(onePart); round != 1 || !started || pendingReopenedInRound(onePart, 1) != nil {
		t.Fatalf("a one-part round resumes at round %d, started %t, reopened %v", round, started, pendingReopenedInRound(onePart, 1))
	}
}

func TestPendingReviewAdditionalImportsKeepCohortContextImmutable(t *testing.T) {
	cohort := tasks.PendingReviewCohort{Subjects: []tasks.PendingReviewRecord{
		{Task: tasks.TaskInstance{Ref: tasks.TaskRef{ID: "already-pending"}}},
	}}
	got := pendingReviewAdditionalImports(cohort, []string{"older-task", "already-pending", "older-task"})
	if len(got) != 1 || got[0] != "older-task" {
		t.Fatalf("additional imports = %v, want [older-task]", got)
	}
}

// An accepted task sits in the review baseline. When the host sends it back to signoff because its
// commit changed after the review, the next round must review it again; a task that simply waits
// for its first signoff is not in the baseline and is left alone.
func TestRequeueChangedReviewsReturnsOnlyAcceptedTasks(t *testing.T) {
	subject := func(id string, phase tasks.PendingReviewPhase) tasks.PendingReviewRecord {
		return tasks.PendingReviewRecord{Task: tasks.TaskInstance{Ref: tasks.TaskRef{ID: id}}, Phase: phase}
	}
	baseline := map[string]string{"changed": "/done/changed", "verified": "/done/verified", "older": "/done/older"}
	cohort := tasks.PendingReviewCohort{Subjects: []tasks.PendingReviewRecord{
		subject("changed", tasks.PendingReviewSignoff),
		subject("verified", tasks.PendingReviewVerify),
		subject("fresh", tasks.PendingReviewSignoff),
	}}
	got := requeueChangedReviews(baseline, cohort)
	if !reflect.DeepEqual(got, []string{"changed"}) {
		t.Fatalf("requeued = %v, want [changed]", got)
	}
	if _, ok := baseline["changed"]; ok || len(baseline) != 2 {
		t.Fatalf("baseline after requeue = %v, want only the changed task removed", baseline)
	}
	if again := requeueChangedReviews(baseline, cohort); again != nil {
		t.Fatalf("a second requeue = %v, want nothing", again)
	}
}

// Each cycle of a ping-pong: verification reopens T2, its accepted rework amends its commit, and that
// change sends the accepted T3 back to signoff. Restarting the round count for T3 every cycle would
// keep T2 below the round cap forever; a completion another session landed still restarts it.
func TestRequeuedTasksKeepCountingTowardTheRoundCap(t *testing.T) {
	const roundCap = 3
	round := 1
	for cycle := 0; signoffRoundOutcome(round, roundCap, true) != signoffCapReached; cycle++ {
		if cycle == 10 {
			t.Fatalf("the ping-pong never reached the round cap of %d", roundCap)
		}
		round++ // the next round reviews T2's rework
		round = nextRoundAfterPending(round, []string{"t3"}, []string{"t3"})
	}
	if got := nextRoundAfterPending(5, []string{"host", "t3"}, []string{"t3"}); got != 1 {
		t.Fatalf("round after another session's completion = %d, want a new count at 1", got)
	}
}

// A loop start that dropped a review says so once, naming each task, and says nothing otherwise.
func TestNoteDroppedFinalReviewsNamesEachTask(t *testing.T) {
	if out := captureStderr(t, func() { noteDroppedFinalReviews(nil) }); out != "" {
		t.Fatalf("nothing dropped printed %q", out)
	}
	one := captureStderr(t, func() { noteDroppedFinalReviews([]string{"left-task"}) })
	for _, want := range []string{"Final review could not resume for 1 task", "This task left 99_done/ before its review finished.", "returned it to the queue", "Task: left-task"} {
		if !strings.Contains(one, want) {
			t.Errorf("notice for one task lacks %q:\n%s", want, one)
		}
	}
	two := captureStderr(t, func() { noteDroppedFinalReviews([]string{"a-task", "b-task"}) })
	if strings.Count(two, "Final review could not resume") != 1 || !strings.Contains(two, "for 2 tasks") ||
		!strings.Contains(two, "Task: a-task") || !strings.Contains(two, "Task: b-task") || !strings.Contains(two, "returned them") {
		t.Errorf("notice for two tasks:\n%s", two)
	}
}
