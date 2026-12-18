package tasks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/AndrewDryga/coop/internal/testutil/starttoken"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
	"github.com/AndrewDryga/coop/internal/ui"

	"time"

	"github.com/AndrewDryga/coop/internal/processidentity"
)

func TestParseLeaseArgs(t *testing.T) {
	req, err := parseLeaseArgs([]string{"--as", "codex@zed", "2026-01-01-x", "--pid", "42", "--", "make", "check"})
	if err != nil || req.id != "2026-01-01-x" || req.actor.Label != "codex@zed" || req.actor.PID != 42 || strings.Join(req.command, " ") != "make check" {
		t.Fatalf("parsed = %+v, %v", req, err)
	}
	for name, args := range map[string][]string{
		"no id":           {"--as", "codex"},
		"unknown flag":    {"x", "--bogus"},
		"bad label":       {"x", "--as", "not ok"},
		"bad pid":         {"x", "--pid", "zero"},
		"two ids":         {"x", "y"},
		"empty command":   {"x", "--"},
		"value-less --as": {"x", "--as"},
	} {
		if _, err := parseLeaseArgs(args); err == nil {
			t.Errorf("%s: %v parsed without error", name, args)
		}
	}
}

// inProgressTask claims a new task at a terminal, as a person. An agent's claim of it after takes
// --force.
func inProgressTask(t *testing.T, root, id string) Item {
	t.Helper()
	writeTaskFile(t, filepath.Join(root, StateTodo, id, "task.md"), "# "+id+"\n")
	if code, err := tasksFolderMove(root, []string{id}, StateInProgress, "claim"); code != 0 || err != nil {
		t.Fatalf("claim %s = %d, %v", id, code, err)
	}
	item, ok := mustCurrentTask(t, root, id)
	if !ok {
		t.Fatalf("task %s vanished", id)
	}
	return item
}

// waitLease polls the task's lease until it reaches state (busy/unleased) or the deadline passes.
func waitLease(t *testing.T, item Item, state taskLeaseState) TaskLeaseObservation {
	t.Helper()
	deadline := time.Now().Add(wait.Deadline) // a fixture guard, not the behavior under test
	for {
		observed := observeTaskLease(item, time.Now())
		// A holder takes the flock first and writes its metadata after, so a busy lease can be
		// observed for a moment as "busy unknown"; the tests assert the holder's identity, so wait
		// for the metadata too.
		settled := observed.State == state && (state != leaseBusy || observed.Provider != "unknown")
		if settled || time.Now().After(deadline) {
			return observed
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A lease covers work in progress. A todo task is refused in the shared block that names claim; a
// blocked or done one cannot be claimed either, so it gets the refusal claim itself gives.
func TestLeaseRequiresAnInProgressTask(t *testing.T) {
	root := t.TempDir()
	for state, id := range map[string]string{StateTodo: "todo", StateBlocked: "blocked", StateDone: "done"} {
		writeTaskFile(t, filepath.Join(root, state, id, "task.md"), "# "+strings.ToUpper(id[:1])+id[1:]+"\n")
	}
	code, err := holdTaskLease(context.Background(), root, leaseRequest{id: "todo"}, time.Millisecond)
	want := "\n✗ Could not lease todo\n\n      It is todo. A lease covers work in progress.\n\n  Claim it first: coop tasks claim todo\n"
	if code != 1 || err == nil || refusal(t, err).Render(ui.Palette{}) != want {
		t.Fatalf("lease on a todo task = %d, %v; want exit 1 and\n%s", code, err, want)
	}
	for _, id := range []string{"blocked", "done"} {
		item, _ := mustCurrentTask(t, root, id)
		code, err := holdTaskLease(context.Background(), root, leaseRequest{id: id}, time.Millisecond)
		if code != 1 || err == nil || refusal(t, err).Render(ui.Palette{}) != refusal(t, claimRefusal(item)).Render(ui.Palette{}) {
			t.Fatalf("lease on a %s task = %d, %v; want exit 1 and the refusal claim gives", id, code, err)
		}
	}
}

func TestLeaseRunsACommandUnderTheLockAndPropagatesItsExit(t *testing.T) {
	root := t.TempDir()
	item := inProgressTask(t, root, "cmd")
	done := make(chan struct{})
	var code int
	var err error
	go func() {
		defer close(done)
		code, err = holdTaskLease(context.Background(), root, leaseRequest{
			id: "cmd", actor: ClaimActor{Label: "codex"}, command: []string{"sh", "-c", "sleep 0.4; exit 3"},
		}, time.Millisecond)
	}()
	if observed := waitLease(t, item, leaseBusy); observed.State != leaseBusy || observed.Provider != "codex" {
		t.Fatalf("lease while the command runs = %+v, want busy codex", observed)
	}
	<-done
	if err != nil || code != 3 {
		t.Fatalf("lease with an exiting command = %d, %v; want the command's exit code", code, err)
	}
	if observed := waitLease(t, item, leaseUnleased); observed.State != leaseUnleased {
		t.Fatalf("lease after the command = %+v, want released", observed)
	}
}

// A command a signal ended is reported by that signal, not as "status -1".
func TestLeaseNamesTheSignalThatEndedItsCommand(t *testing.T) {
	root := t.TempDir()
	inProgressTask(t, root, "killed")
	var code int
	var err error
	out := captureStderr(t, func() {
		code, err = holdTaskLease(context.Background(), root, leaseRequest{
			id: "killed", actor: ClaimActor{Label: "codex"}, command: []string{"sh", "-c", "kill -KILL $$"},
		}, time.Millisecond)
	})
	if err != nil || code == 0 {
		t.Fatalf("lease with a killed command = %d, %v; want a failing exit", code, err)
	}
	if !strings.Contains(out, "the command was ended by signal killed") || strings.Contains(out, "status -1") {
		t.Errorf("lease end did not name the signal:\n%s", out)
	}
}

func TestLeaseHoldReleasesWhenTheBoundProcessDies(t *testing.T) {
	root := t.TempDir()
	item := inProgressTask(t, root, "held")
	sleeper, stop := sleeperActor(t, "codex")
	done := make(chan struct{})
	var code int
	var err error
	go func() {
		defer close(done)
		code, err = holdTaskLease(context.Background(), root, leaseRequest{id: "held", actor: sleeper}, 20*time.Millisecond)
	}()
	if observed := waitLease(t, item, leaseBusy); observed.State != leaseBusy {
		t.Fatalf("held lease = %+v, want busy", observed)
	}
	stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the holder did not notice its bound process dying")
	}
	if err != nil || code != 0 {
		t.Fatalf("holder after its process died = %d, %v", code, err)
	}
	if observed := waitLease(t, item, leaseUnleased); observed.State != leaseUnleased {
		t.Fatalf("lease after the holder exited = %+v, want released", observed)
	}
}

func TestLeaseHoldStopsWhenCancelledOrWhenTheTaskMoves(t *testing.T) {
	root := t.TempDir()
	item := inProgressTask(t, root, "moving")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	var code int
	var err error
	go func() {
		defer close(done)
		code, err = holdTaskLease(ctx, root, leaseRequest{id: "moving", actor: ClaimActor{Label: "claude"}}, 20*time.Millisecond)
	}()
	if observed := waitLease(t, item, leaseBusy); observed.State != leaseBusy || observed.Provider != "claude" {
		t.Fatalf("held lease = %+v, want busy claude", observed)
	}
	cancel()
	<-done
	if err != nil || code != 0 {
		t.Fatalf("stopped holder = %d, %v", code, err)
	}

	item = inProgressTask(t, root, "moved")
	outputPath := filepath.Join(t.TempDir(), "holder.log")
	output, err := os.Create(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	holder := exec.Command(os.Args[0], "-test.run=^TestDoneStopsTheCallersOwnLeaseHolderOnly$", "-test.v")
	holder.Env = append(os.Environ(),
		"COOP_LEASE_HELPER=1", TestLeaseAuthorityRootEnv+"="+os.Getenv(TestLeaseAuthorityRootEnv),
		"COOP_TEST_LEASE_HOLDER_ROOT="+root, "COOP_TEST_LEASE_HOLDER_TASK=moved",
		"COOP_TEST_LEASE_HOLDER_ACTOR_PID=0", "COOP_TEST_LEASE_HOLDER_ACTOR_START=")
	holder.Stdout, holder.Stderr = output, output
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	heldDone := make(chan struct{})
	var holderErr error
	go func() {
		defer close(heldDone)
		holderErr = holder.Wait()
	}()
	t.Cleanup(func() {
		_ = holder.Process.Kill()
		select {
		case <-heldDone:
		case <-time.After(wait.Deadline):
			t.Error("lease holder did not exit after cleanup")
		}
	})
	readOutput := func() string {
		body, err := os.ReadFile(outputPath)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	// Metadata precedes the final acquisition check. The CLI announces its held lease only
	// after that check returns, so moving on this line tests a holder, not a stale candidate.
	wait.For(t, "holder completed lease acquisition", func() bool {
		if strings.Contains(readOutput(), "Leased moved as codex\n  Holding until") {
			return true
		}
		select {
		case <-heldDone:
			t.Fatalf("holder exited before acquiring its lease: %v\n%s", holderErr, readOutput())
		default:
		}
		return false
	})
	if observed := observeTaskLease(item, time.Now()); observed.State != leaseBusy || observed.Provider != "codex" {
		t.Fatalf("ready holder lease = %+v, want busy codex", observed)
	}
	if err := MoveTaskDir(root, item, StateBlocked); err != nil {
		t.Fatalf("move the leased task: %v", err)
	}
	select {
	case <-heldDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the holder did not notice the task leaving in_progress")
	}
	if holderErr != nil || !strings.Contains(readOutput(), "HOLDER_EXIT code=0 err=<nil>") {
		t.Fatalf("holder after the task moved: %v\n%s", holderErr, readOutput())
	}
	if observed := observeTaskLease(item, time.Now()); observed.State != leaseUnleased {
		t.Fatalf("lease after the holder exited = %+v, want released", observed)
	}
	if leaseAuthorityMetadataExists(root, item.ID) {
		t.Fatal("holder left its lease metadata after releasing")
	}
}

func TestLeaseRejectsATaskMovedDuringAcquisition(t *testing.T) {
	root := t.TempDir()
	item := inProgressTask(t, root, "acquiring")
	entered, resume := make(chan struct{}), make(chan struct{})
	var pause, release sync.Once
	owner := testLeaseOwner()
	owner.Now = func() time.Time {
		pause.Do(func() { close(entered); <-resume })
		return time.Now()
	}
	done := make(chan struct{})
	var lease *TaskLease
	var err error
	go func() {
		defer close(done)
		lease, _, err = TryTaskLease(root, item, owner)
	}()
	t.Cleanup(func() {
		release.Do(func() { close(resume) })
		select {
		case <-done:
			if lease != nil {
				_ = lease.Release()
			}
		case <-time.After(wait.Deadline):
			t.Error("lease acquisition did not finish after cleanup")
		}
	})
	select {
	case <-entered:
	case <-time.After(wait.Deadline):
		t.Fatal("lease acquisition did not reach its clock")
	}
	if err := MoveTaskDir(root, item, StateBlocked); err != nil {
		t.Fatal(err)
	}
	release.Do(func() { close(resume) })
	select {
	case <-done:
	case <-time.After(wait.Deadline):
		t.Fatal("lease acquisition did not finish after the move")
	}
	if lease != nil || !errors.Is(err, errLeaseCandidateGone) {
		t.Fatalf("lease after an acquisition-time move = %v, %v; want a stale-candidate refusal", lease, err)
	}
	if observed := observeTaskLease(item, time.Now()); observed.State != leaseUnleased {
		t.Fatalf("rejected candidate left a held lease: %+v", observed)
	}
	if leaseAuthorityMetadataExists(root, item.ID) {
		t.Fatal("rejected candidate left lease metadata")
	}
}

func TestLeaseRefusesAHeldLease(t *testing.T) {
	root := t.TempDir()
	item := inProgressTask(t, root, "taken")
	lease, _, err := TryTaskLease(root, item, testLeaseOwner())
	if err != nil || lease == nil {
		t.Fatalf("first lease: %v", err)
	}
	defer lease.Release()
	code, err := holdTaskLease(context.Background(), root, leaseRequest{id: "taken"}, time.Millisecond)
	// testLeaseOwner's clock is frozen in the past, so its lease reads as stalled — still held.
	if code != 1 || err == nil || !strings.Contains(err.Error(), "already leased") || !strings.Contains(err.Error(), "codex") {
		t.Fatalf("second lease = %d, %v; want a refusal naming the holder", code, err)
	}
}

// The point of the lease: a loop in the same checkout treats an outside holder exactly like another
// iteration and moves on, then resumes the task once the holder is gone.
func TestLoopSkipsATaskLeasedOutside(t *testing.T) {
	root := t.TempDir()
	writeTaskFile(t, filepath.Join(root, StateInProgress, "outside", "task.md"), "# Outside\n")
	item, _ := mustCurrentTask(t, root, "outside")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = holdTaskLease(ctx, root, leaseRequest{id: "outside", actor: ClaimActor{Label: "codex"}}, 20*time.Millisecond)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(wait.Deadline):
			t.Error("outside lease holder did not drain")
		}
	})
	waitLease(t, item, leaseBusy)
	assignment, err := AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "")
	if lease := assignment.Lease; lease != nil {
		t.Cleanup(func() { _ = lease.Release() })
	}
	if err != nil || assignment.Outcome != AssignmentUnavailable || assignment.Busy.Busy != 1 {
		t.Fatalf("loop assignment beside an outside lease = %+v, %v; want unavailable with one busy task", assignment, err)
	}
	cancel()
	<-done
	waitLease(t, item, leaseUnleased)
	assignment, err = AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "")
	if lease := assignment.Lease; lease != nil {
		t.Cleanup(func() { _ = lease.Release() })
	}
	if err != nil || assignment.Outcome != assignmentReady || assignment.Task.Item.ID != "outside" {
		t.Fatalf("loop assignment after the holder stopped = %+v, %v; want the task resumed", assignment, err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestCmdTasksFolderLeaseDispatch(t *testing.T) {
	root := t.TempDir()
	inProgressTask(t, root, "dispatch")
	if code, err := CmdTasksFolder("", root, []string{"lease", "dispatch", "--as", "codex", "--", "true"}); code != 0 || err != nil {
		t.Fatalf("lease via the dispatcher = %d, %v", code, err)
	}
	if code, err := CmdTasksFolder("", root, []string{"lease", "dispatch", "--bogus"}); code != 2 || err == nil {
		t.Fatalf("unknown lease flag = %d, %v; want a usage error", code, err)
	}
	if code, err := CmdTasksFolder("", root, []string{"lease", "dispatch", "--", "sh", "-c", "exit 7"}); code != 7 || err != nil {
		t.Fatalf("lease command exit via the dispatcher = %d, %v; want 7", code, err)
	}
	if !slices.Contains(TasksVerbs, "lease") {
		t.Error("lease must be a recognized tasks verb")
	}
	if code, err := CmdTasksFolder("", root, []string{"lease", "dispatch", "--pid", "999999999"}); code != 1 || err == nil || !strings.Contains(err.Error(), "No live process with a readable identity at PID 999999999") {
		t.Fatalf("lease bound to a missing process = %d, %v; want a refusal", code, err)
	}
	if _, err := os.Stat(filepath.Join(root, StateInProgress, "dispatch")); err != nil {
		t.Fatalf("leasing must never move the task: %v", err)
	}
}

// A holder the same agent started stands down when that agent finishes the task; any other lease
// — a loop iteration's, or a holder bound to someone else — still refuses the completion.
func TestDoneStopsTheCallersOwnLeaseHolderOnly(t *testing.T) {
	if id := os.Getenv("COOP_TEST_LEASE_HOLDER_TASK"); id != "" {
		pid, _ := strconv.Atoi(os.Getenv("COOP_TEST_LEASE_HOLDER_ACTOR_PID"))
		actor := ClaimActor{Label: "codex", PID: pid, StartToken: os.Getenv("COOP_TEST_LEASE_HOLDER_ACTOR_START")}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM) // as the CLI does
		defer stop()
		req := leaseRequest{id: id, actor: actor}
		if command := os.Getenv("COOP_TEST_LEASE_HOLDER_COMMAND"); command != "" {
			req.command = []string{"sh", "-c", command}
		}
		code, err := holdTaskLease(ctx, os.Getenv("COOP_TEST_LEASE_HOLDER_ROOT"), req, 20*time.Millisecond)
		fmt.Printf("HOLDER_EXIT code=%d err=%v\n", code, err)
		return
	}
	root := t.TempDir()
	me := selfActor(t, "codex")
	startHolder := func(id string, actor ClaimActor) *exec.Cmd {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestDoneStopsTheCallersOwnLeaseHolderOnly$", "-test.v")
		cmd.Env = append(os.Environ(),
			"COOP_LEASE_HELPER=1", TestLeaseAuthorityRootEnv+"="+os.Getenv(TestLeaseAuthorityRootEnv),
			"COOP_TEST_LEASE_HOLDER_ROOT="+root, "COOP_TEST_LEASE_HOLDER_TASK="+id,
			"COOP_TEST_LEASE_HOLDER_ACTOR_PID="+strconv.Itoa(actor.PID), "COOP_TEST_LEASE_HOLDER_ACTOR_START="+actor.StartToken)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		// The lock precedes identity publication. Waiting only for "busy" raced the
		// holder's startup in 9/10 race runs and tested an unauthenticated holder.
		deadline := time.Now().Add(wait.Deadline)
		for {
			meta, ok := readLeaseAuthorityMetadata(root, id)
			if ok && meta.ControllerPID == cmd.Process.Pid && meta.ActorPID == actor.PID && meta.ActorStart == actor.StartToken {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("holder did not publish its identity")
			}
			time.Sleep(10 * time.Millisecond)
		}
		return cmd
	}

	mine := inProgressTask(t, root, "mine")
	if err := RewriteSubtasks(mine.Dir, []Subtask{{Text: "required checks passed", Done: true}}); err != nil {
		t.Fatal(err)
	}
	holder := startHolder("mine", me)
	if observed := waitLease(t, mine, leaseBusy); observed.State != leaseBusy {
		t.Fatalf("own holder never took the lease: %+v", observed)
	}
	if err := RewriteSubtasks(mine.Dir, []Subtask{{Text: "required check still pending"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := tasksFolderMoveWith(root, []string{"mine"}, StateDone, "done", claimOptions{actor: me}); !errors.Is(err, ErrIncompleteChecklist) {
		t.Fatalf("unfinished own task = %v", err)
	}
	if observed := observeTaskLease(mine, time.Now()); observed.State != leaseBusy {
		t.Fatal("unfinished completion stopped its own lease holder")
	}
	if err := RewriteSubtasks(mine.Dir, []Subtask{{Text: "required checks passed", Done: true}}); err != nil {
		t.Fatal(err)
	}
	if code, err := tasksFolderMoveWith(root, []string{"mine"}, StateDone, "done", claimOptions{actor: me}); code != 0 || err != nil {
		t.Fatalf("done beside my own holder = %d, %v; want the holder stopped and the task completed", code, err)
	}
	if _, err := os.Stat(filepath.Join(root, StateDone, "mine")); err != nil {
		t.Fatalf("task not completed: %v", err)
	}
	if err := holder.Wait(); err != nil {
		t.Fatalf("own holder exited with %v after being told to stand down", err)
	}

	other, _ := sleeperActor(t, "claude")
	theirs := inProgressTask(t, root, "theirs")
	if err := RewriteSubtasks(theirs.Dir, []Subtask{{Text: "required checks passed", Done: true}}); err != nil {
		t.Fatal(err)
	}
	startHolder("theirs", other)
	waitLease(t, theirs, leaseBusy)
	if code, err := tasksFolderMoveWith(root, []string{"theirs"}, StateDone, "done", claimOptions{actor: me}); code == 0 || err == nil || !strings.Contains(err.Error(), "leased by another controller") {
		t.Fatalf("done beside someone else's holder = %d, %v; want a refusal", code, err)
	}
	if observed := observeTaskLease(theirs, time.Now()); observed.State == leaseUnleased {
		t.Fatal("someone else's holder must not be stopped")
	}

	loop := inProgressTask(t, root, "loop")
	if err := RewriteSubtasks(loop.Dir, []Subtask{{Text: "required checks passed", Done: true}}); err != nil {
		t.Fatal(err)
	}
	lease, _, err := TryTaskLease(root, loop, TaskLeaseOwner{RunID: "run-1", PID: os.Getpid(), Provider: "codex", Target: "codex", ActorPID: me.PID, ActorStart: me.StartToken})
	if err != nil || lease == nil {
		t.Fatalf("loop lease: %v", err)
	}
	defer lease.Release()
	if code, err := tasksFolderMoveWith(root, []string{"loop"}, StateDone, "done", claimOptions{actor: me}); code == 0 || err == nil || !strings.Contains(err.Error(), "leased by another controller") {
		t.Fatalf("done beside a loop iteration's lease = %d, %v; want a refusal (and this process alive)", code, err)
	}
}

// A leased command that ignores SIGTERM is killed by its holder after leaseCommandStopDelay; done
// waits that long and more for the release instead of failing first.
func TestStopOwnLeaseHolderOutwaitsACommandThatIgnoresTerm(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out the holder's stop delay")
	}
	root := t.TempDir()
	me := selfActor(t, "codex")
	item := inProgressTask(t, root, "stubborn")
	marker := filepath.Join(t.TempDir(), "trapped")
	cmd := exec.Command(os.Args[0], "-test.run=^TestDoneStopsTheCallersOwnLeaseHolderOnly$", "-test.v")
	cmd.Env = append(os.Environ(),
		"COOP_LEASE_HELPER=1", TestLeaseAuthorityRootEnv+"="+os.Getenv(TestLeaseAuthorityRootEnv),
		"COOP_TEST_LEASE_HOLDER_ROOT="+root, "COOP_TEST_LEASE_HOLDER_TASK="+item.ID,
		"COOP_TEST_LEASE_HOLDER_ACTOR_PID="+strconv.Itoa(me.PID), "COOP_TEST_LEASE_HOLDER_ACTOR_START="+me.StartToken,
		"COOP_TEST_LEASE_HOLDER_COMMAND=trap '' TERM; touch "+marker+"; exec sleep 60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	wait.For(t, "leased command ignores TERM", func() bool {
		meta, ok := readLeaseAuthorityMetadata(root, item.ID)
		return ok && meta.ControllerPID == cmd.Process.Pid && pathExists(marker)
	})
	if err := stopOwnLeaseHolder(root, item, me); err != nil {
		t.Fatalf("stopOwnLeaseHolder = %v; want the holder stopped once its command was killed", err)
	}
	if observed := observeTaskLease(item, time.Now()); observed.State != leaseUnleased {
		t.Fatalf("lease after stopping its holder = %+v, want released", observed)
	}
}

// startLeaseHolderProcess runs `coop tasks lease`'s hold loop in a child process bound to actor, as
// an agent's background holder runs, and waits until it holds the lease. The returned func waits
// for the child to exit and returns everything it printed.
func startLeaseHolderProcess(t *testing.T, root, id string, actor ClaimActor) func() string {
	t.Helper()
	outputPath := filepath.Join(t.TempDir(), "holder.log")
	output, err := os.Create(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = output.Close() })
	cmd := exec.Command(os.Args[0], "-test.run=^TestDoneStopsTheCallersOwnLeaseHolderOnly$", "-test.v")
	cmd.Env = append(os.Environ(),
		"COOP_LEASE_HELPER=1", TestLeaseAuthorityRootEnv+"="+os.Getenv(TestLeaseAuthorityRootEnv),
		"COOP_TEST_LEASE_HOLDER_ROOT="+root, "COOP_TEST_LEASE_HOLDER_TASK="+id,
		"COOP_TEST_LEASE_HOLDER_ACTOR_PID="+strconv.Itoa(actor.PID), "COOP_TEST_LEASE_HOLDER_ACTOR_START="+actor.StartToken)
	cmd.Stdout, cmd.Stderr = output, output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var waitErr error
	go func() { waitErr = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		select {
		case <-done:
		case <-time.After(wait.Deadline):
			t.Error("lease holder did not exit after cleanup")
		}
	})
	read := func() string {
		body, err := os.ReadFile(outputPath)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	wait.For(t, "holder took its lease", func() bool {
		if strings.Contains(read(), "  Holding until") {
			return true
		}
		select {
		case <-done:
			t.Fatalf("holder exited before taking its lease: %v\n%s", waitErr, read())
		default:
		}
		return false
	})
	return func() string {
		t.Helper()
		select {
		case <-done:
		case <-time.After(wait.Deadline):
			t.Fatalf("lease holder did not exit:\n%s", read())
		}
		return read()
	}
}

// A lease a person takes at a terminal names that person, as their claim does, never "agent".
func TestAPersonsLeaseNamesThePerson(t *testing.T) {
	t.Setenv("USER", "alice")
	old := stdinIsTerminal
	stdinIsTerminal = func() bool { return true }
	t.Cleanup(func() { stdinIsTerminal = old })
	root := t.TempDir()
	item := inProgressTask(t, root, "mine")
	out := captureStderr(t, func() {
		done := make(chan struct{})
		go func() {
			defer close(done)
			if code, err := CmdTasksFolder("", root, []string{"lease", "mine", "--", "sleep", "1"}); code != 0 || err != nil {
				t.Errorf("lease at a terminal = %d, %v", code, err)
			}
		}()
		if observed := waitLease(t, item, leaseBusy); observed.Provider != "alice" {
			t.Errorf("a person's lease is held by %q, want alice", observed.Provider)
		}
		if marker := inProgressMarker(item); !strings.HasSuffix(marker, "Reserved by alice") {
			t.Errorf("listing of a person's lease = %q, want it reserved by alice", marker)
		}
		<-done
	})
	if !strings.HasPrefix(out, "✓ Leased mine as alice\n") {
		t.Fatalf("lease output =\n%s", out)
	}
}

func TestListShowsAHeldLeaseBesideTheClaim(t *testing.T) {
	root := t.TempDir()
	item := inProgressTask(t, root, "both")
	if code, err := tasksFolderMoveWith(root, []string{"both"}, StateInProgress, "claim", claimOptions{actor: selfActor(t, "codex"), force: true}); code != 0 || err != nil {
		t.Fatalf("bound claim = %d, %v", code, err)
	}
	lease, _, err := TryTaskLease(root, item, TaskLeaseOwner{RunID: "lease:codex", PID: os.Getpid(), Provider: "codex", Target: "codex"})
	if err != nil || lease == nil {
		t.Fatalf("lease: %v", err)
	}
	defer lease.Release()
	out := captureStdout(t, func() { _, _ = tasksFolderList(root, false) })
	if !strings.Contains(out, fmt.Sprintf("claimed by codex (PID %d) · Reserved by codex", os.Getpid())) {
		t.Fatalf("a claimed and leased task must show both:\n%s", out)
	}
}

// A loop killed after its worker moved the task to done, and before Coop accepted the move, leaves
// the lease record behind with no receipt: the listing says so on that row and names the command
// that finishes it. A task being finished right now, an accepted one and an ordinary done one say
// nothing.
func TestListMarksADoneTaskItsLoopStoppedBeforeCoopAcceptedIt(t *testing.T) {
	const marker = "Its loop stopped before co:op accepted it · finish it: coop loop"
	root := t.TempDir()
	leasedToDone := func(id string) (*TaskLease, Item) {
		t.Helper()
		item := taskForLease(t, root, StateInProgress, id)
		lease, _, err := TryTaskLease(root, item, testLeaseOwner())
		if err != nil || lease == nil {
			t.Fatalf("lease %s: %v", id, err)
		}
		if err := MoveTaskDir(root, item, StateDone); err != nil {
			t.Fatal(err)
		}
		done, _ := mustCurrentTask(t, root, id)
		return lease, done
	}
	// The controller dies holding the lease: the kernel drops the lock, the metadata stays.
	killed := func(lease *TaskLease) {
		t.Helper()
		lease.Quiesce()
		if err := unlockLeaseFile(lease.authority); err != nil {
			t.Fatal(err)
		}
		lease.authority = nil
	}
	rowOf := func(out, id string) string { // the line above the id, which is last in its row
		t.Helper()
		lines := strings.Split(out, "\n")
		for i := len(lines) - 1; i > 0; i-- {
			if strings.TrimSpace(lines[i]) == id {
				return strings.TrimSpace(lines[i-1])
			}
		}
		t.Fatalf("no row for %s:\n%s", id, out)
		return ""
	}

	unaccepted, _ := leasedToDone("a-unaccepted")
	killed(unaccepted)
	held, _ := leasedToDone("b-being-finished")
	defer held.Release()
	accepted, acceptedDone := leasedToDone("c-accepted-then-killed")
	if err := accepted.MarkCompleted(acceptedDone.Dir); err != nil {
		t.Fatal(err)
	}
	killed(accepted)
	released, releasedDone := leasedToDone("d-accepted")
	if err := released.MarkCompleted(releasedDone.Dir); err != nil {
		t.Fatal(err)
	}
	if err := released.Release(); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(root, StateDone, "e-done-by-hand", "task.md"), "# e-done-by-hand\n")

	out := captureStdout(t, func() { _, _ = tasksFolderList(root, false) })
	if got := rowOf(out, "a-unaccepted"); got != marker {
		t.Errorf("the unaccepted task's marker = %q, want %q:\n%s", got, marker, out)
	}
	if strings.Count(out, marker) != 1 {
		t.Errorf("only the unaccepted task is marked:\n%s", out)
	}

	// Its next loop restores the task to in progress for a new attempt, and the marker goes with it.
	if err := ReconcileInterruptedCompletions([]string{root}); err != nil {
		t.Fatal(err)
	}
	if out := captureStdout(t, func() { _, _ = tasksFolderList(root, false) }); strings.Contains(out, marker) {
		t.Errorf("the marker outlived the loop that settled the task:\n%s", out)
	}
}

func TestLeaseBindsToTheTasksClaimantWhenItsOwnAncestryIsGone(t *testing.T) {
	root := t.TempDir()
	me := selfActor(t, "claude")
	inProgressTask(t, root, "mine")
	if _, err := claimTaskOwnerRecord(root, "mine", claimOptions{actor: me, force: true}); err != nil {
		t.Fatal(err)
	}
	// The holder found no agent above itself (its tool-call shell already exited): it follows the
	// live claim the same agent made a moment earlier, label included.
	req := bindLeaseToClaimant(root, leaseRequest{id: "mine"})
	if req.actor.PID != me.PID || req.actor.StartToken != me.StartToken || req.actor.Label != "claude" || !req.claimant {
		t.Fatalf("unbound holder did not follow the claimant: %+v (claimant %+v)", req, me)
	}
	if req := bindLeaseToClaimant(root, leaseRequest{id: "mine", actor: ClaimActor{Label: "codex@zed"}}); req.actor.Label != "codex@zed" || req.actor.PID != me.PID {
		t.Fatalf("--as label lost while following the claimant: %+v", req)
	}

	// A claimant that is gone (its pid reused by another process here) binds nothing: the holder
	// then holds until the task moves or it is stopped.
	inProgressTask(t, root, "stale")
	stale := ClaimActor{Label: "codex", PID: me.PID, StartToken: processidentity.StartToken(1)}
	if _, err := claimTaskOwnerRecord(root, "stale", claimOptions{actor: stale, force: true}); err != nil {
		t.Fatal(err)
	}
	if req := bindLeaseToClaimant(root, leaseRequest{id: "stale"}); req.actor.PID != 0 || req.claimant {
		t.Fatalf("holder bound to a claimant that is gone: %+v", req)
	}

	// A person's claim carries no process, so there is nothing to follow.
	inProgressTask(t, root, "human")
	if _, err := claimTaskOwnerRecord(root, "human", claimOptions{}); err != nil {
		t.Fatal(err)
	}
	if req := bindLeaseToClaimant(root, leaseRequest{id: "human"}); req.actor.PID != 0 || req.claimant {
		t.Fatalf("holder bound to a person's claim: %+v", req)
	}
}

// A lease holder or a claimant that another operating system recorded names a pid this kernel
// cannot check. done never signals such a holder, even one bound to the caller's own identity, and
// a new holder never binds to such a claimant, whose exit it could never see.
func TestLeaseNeverActsOnAnotherSystemsProcess(t *testing.T) {
	root := t.TempDir()
	me := selfActor(t, "codex")
	bystander, _ := sleeperActor(t, "bystander") // the pid a wrong signal would reach

	held := inProgressTask(t, root, "held")
	if err := RewriteSubtasks(held.Dir, []Subtask{{Text: "required checks passed", Done: true}}); err != nil {
		t.Fatal(err)
	}
	lease, _, err := TryTaskLease(root, held, TaskLeaseOwner{
		RunID: leaseHolderRunPrefix + "codex", PID: bystander.PID, Provider: "codex", Target: "codex",
		ControllerStart: starttoken.Foreign(), ActorPID: me.PID, ActorStart: me.StartToken,
	})
	if err != nil || lease == nil {
		t.Fatalf("lease: %v", err)
	}
	defer lease.Release()
	// A signal would be followed by a five-second wait for a release that never comes, and an error.
	if err := stopOwnLeaseHolder(root, held, me); err != nil {
		t.Fatalf("stopOwnLeaseHolder over another system's holder = %v; want it left alone", err)
	}
	if observed := observeTaskLease(held, time.Now()); observed.State != leaseBusy {
		t.Fatalf("another system's holder lost its lease: %+v", observed)
	}
	if code, err := tasksFolderMoveWith(root, []string{"held"}, StateDone, "done", claimOptions{actor: me}); code == 0 || err == nil || !strings.Contains(err.Error(), "leased by another controller") {
		t.Fatalf("done beside another system's holder = %d, %v; want a refusal", code, err)
	}

	inProgressTask(t, root, "far")
	far := ClaimActor{Label: "codex", PID: bystander.PID, StartToken: starttoken.Foreign()}
	if _, err := claimTaskOwnerRecord(root, "far", claimOptions{actor: far, force: true}); err != nil {
		t.Fatal(err)
	}
	if req := bindLeaseToClaimant(root, leaseRequest{id: "far"}); req.actor.PID != 0 || req.claimant {
		t.Fatalf("holder bound to another system's claimant: %+v", req)
	}
}
