package forkspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestServiceLaunchWaitsForSandboxMountWindow(t *testing.T) {
	t.Setenv(TestExecutionRegistryRootEnv, t.TempDir())
	repo := t.TempDir()
	shared, err := LockServiceLaunch(context.Background(), repo, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	acquired := make(chan func(), 1)
	go func() {
		unlock, err := LockServiceLaunch(ctx, repo, true)
		if err != nil {
			acquired <- nil
			return
		}
		acquired <- unlock
	}()
	select {
	case unlock := <-acquired:
		if unlock != nil {
			unlock()
		}
		t.Fatal("exclusive service launch entered while a sandbox held the shared mount window")
	case <-time.After(50 * time.Millisecond):
	}
	shared()
	select {
	case unlock := <-acquired:
		if unlock == nil {
			t.Fatal("exclusive service launch failed after the sandbox left")
		}
		unlock()
	case <-ctx.Done():
		t.Fatal("exclusive service launch did not resume after the sandbox left")
	}
	if observations, problems := Executions(repo); len(observations) != 0 || len(problems) != 0 {
		t.Fatalf("service launch authority polluted execution observations: %+v, %v", observations, problems)
	}
}

func TestServiceLaunchLockFollowsMovedRepositoryNotReplacement(t *testing.T) {
	t.Setenv(TestExecutionRegistryRootEnv, t.TempDir())
	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	moved := filepath.Join(parent, "moved")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	before, err := ServiceLaunchLockPath(repo)
	if err != nil {
		t.Fatal(err)
	}
	shared, err := LockServiceLaunch(context.Background(), repo, false)
	if err != nil {
		t.Fatal(err)
	}
	defer shared()
	if err := os.Rename(repo, moved); err != nil {
		t.Fatal(err)
	}
	after, err := ServiceLaunchLockPath(moved)
	if err != nil || after != before {
		t.Fatalf("moved repository lock = %q, %v; want %q", after, err, before)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Millisecond)
	defer cancel()
	if unlock, err := LockServiceLaunch(ctx, moved, true); !errors.Is(err, context.DeadlineExceeded) {
		if unlock != nil {
			unlock()
		}
		t.Fatalf("moved checkout escaped its shared lock: %v", err)
	}
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	replacement, err := ServiceLaunchLockPath(repo)
	if err != nil || replacement == before {
		t.Fatalf("replacement lock = %q, %v; want a distinct inode key", replacement, err)
	}
	separate, err := LockServiceLaunch(context.Background(), repo, true)
	if err != nil {
		t.Fatalf("replacement incorrectly waited for moved checkout: %v", err)
	}
	separate()
}

func TestExecutionRegistryTracksAllBoundIdentityAndExactCleanup(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	makeGenerationWorkspace(t, repo, "perf")
	identity := ensureTestGeneration(t, repo, "perf")
	workspace := Workspace(repo, "perf")
	record, err := BeginExecution(repo, ExecutionSpec{
		Kind: ExecutionForkLoop, Role: ExecutionRoleDetachedWorker, Workspace: workspace, Fork: &identity,
		Task:     &ExecutionTaskRef{QueueID: strings.Repeat("a", 32), TaskID: strings.Repeat("b", 32), ID: "task", Assignment: strings.Repeat("c", 32)},
		SourceID: "run-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	assertForkStatePerm(t, StateDir(repo), 0o700)
	assertForkStatePerm(t, executionDir(repo), 0o700)
	assertForkStatePerm(t, filepath.Join(executionDir(repo), record.ID+".json"), 0o600)
	got, problems := Executions(repo)
	if len(problems) != 0 || len(got) != 1 || !got[0].Running || !got[0].Active || got[0].Record.Fork == nil || *got[0].Record.Fork != identity {
		t.Fatalf("executions = %#v, problems=%v", got, problems)
	}
	wrong := record
	wrong.Token = "linux-proc-v1:wrong:1"
	if err := EndExecution(repo, wrong); err == nil {
		t.Fatal("wrong process identity removed an execution record")
	}
	if err := EndExecution(repo, record); err != nil {
		t.Fatal(err)
	}
	if got, problems := Executions(repo); len(got) != 0 || len(problems) != 0 {
		t.Fatalf("after cleanup = %#v, problems=%v", got, problems)
	}
}

func TestForkExecutionReservationSerializesMutationAndWarmDoesNotCountActive(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	makeGenerationWorkspace(t, repo, "perf")
	identity := ensureTestGeneration(t, repo, "perf")
	unlock, err := LockState(repo, identity.Name)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	var record ExecutionRecord
	var release sync.Once
	unlockOnce := func() { release.Do(unlock) }
	done := make(chan struct{})
	t.Cleanup(func() {
		unlockOnce()
		select {
		case <-done:
			_ = EndExecution(repo, record)
		case <-time.After(5 * time.Second):
			t.Error("execution publisher cleanup did not finish")
		}
	})
	go func() {
		defer close(done)
		var beginErr error
		record, beginErr = BeginExecution(repo, ExecutionSpec{
			Kind: ExecutionForkACP, Role: ExecutionRoleWarm,
			Workspace: Workspace(repo, identity.Name), Fork: &identity, SourceID: "warm-1",
		})
		result <- beginErr
	}()
	deadline := time.NewTimer(60 * time.Second)
	defer deadline.Stop()
	for {
		buf := make([]byte, 1<<20)
		stacks := string(buf[:runtime.Stack(buf, true)])
		blocked := false
		for _, stack := range strings.Split(stacks, "\n\n") {
			if strings.Contains(stack, "internal/forkspace.BeginExecution") && strings.Contains(stack, "internal/forkspace.LockStateContext") {
				blocked = true
				break
			}
		}
		select {
		case err := <-result:
			t.Fatalf("activity publication ignored lifecycle lock: %v", err)
		default:
		}
		if blocked {
			break
		}
		select {
		case <-deadline.C:
			t.Fatal("execution publisher never entered the held lifecycle lock")
		case <-time.After(5 * time.Millisecond):
		}
	}
	unlockOnce()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("execution publisher did not finish after unlock")
	}
	observations, problems := Executions(repo)
	if len(problems) != 0 || len(observations) != 1 || observations[0].Active || !observations[0].Running {
		t.Fatalf("warm execution = %+v, problems=%v", observations, problems)
	}
	unlock, err = LockState(repo, identity.Name)
	if err != nil {
		t.Fatal(err)
	}
	guardErr := RequireNoForkExecutionsLocked(repo, identity)
	unlock()
	if guardErr == nil || !strings.Contains(guardErr.Error(), "warm activity") {
		t.Fatalf("mutation guard = %v", guardErr)
	}
	if err := UpdateExecutionRoleBySource(repo, "warm-1", ExecutionRoleActive); err != nil {
		t.Fatal(err)
	}
	observations, _ = Executions(repo)
	if len(observations) != 1 || !observations[0].Active || observations[0].Record.Role != ExecutionRoleActive {
		t.Fatalf("activated execution = %+v", observations)
	}
	if err := EndExecution(repo, record); err != nil {
		t.Fatalf("original process authority could not clean a role-updated record: %v", err)
	}
	record = ExecutionRecord{}
	if observations, problems = Executions(repo); len(observations) != 0 || len(problems) != 0 {
		t.Fatalf("role-updated execution remained after exact cleanup: %+v, problems=%v", observations, problems)
	}
}

func TestExecutionRegistryReportsCorruptSiblingWithoutHidingHealthy(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	workspace := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	record, err := BeginExecution(repo, ExecutionSpec{Kind: ExecutionInteractive, Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = EndExecution(repo, record) })
	if err := os.WriteFile(filepath.Join(executionDir(repo), strings.Repeat("d", 32)+".json"), []byte("not-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, problems := Executions(repo)
	if len(got) != 1 || len(problems) != 1 {
		t.Fatalf("executions = %#v, problems=%v", got, problems)
	}
}

// Builds up to v12.1.0 wrote to a fallback registry when the project's own could not be made. This
// one no longer reads it: a record left there is reported by path as a problem, which blocks every
// fork mutation, and the file stays as it is. Every new record goes to the project's own registry.
func TestExecutionRegistryRefusesTheFallbackAnOlderBuildWrote(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	workspace := filepath.Join(repo, "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(TestExecutionRegistryRootEnv, t.TempDir())
	fallback, err := oldExecutionDir(repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(fallback, 0o700); err != nil {
		t.Fatal(err)
	}
	if observations, problems := Executions(repo); len(observations) != 0 || len(problems) != 0 {
		t.Fatalf("an empty old folder: observations = %#v, problems = %v", observations, problems)
	}
	old := ExecutionRecord{Version: executionRecordVersion, ID: newExecutionID(), Kind: ExecutionInteractive,
		Role: ExecutionRoleActive, Workspace: workspace, SourceID: "older-build", PID: os.Getpid(),
		Token: ProcStartToken(os.Getpid()), StartedAt: time.Now().UTC()}
	body, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(fallback, old.ID+".json")
	if err := os.WriteFile(path, append(body, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	observations, problems := Executions(repo)
	if len(observations) != 0 || len(problems) != 1 || !strings.Contains(problems[0].Error(), path) ||
		!strings.Contains(problems[0].Error(), "v12.1.0") {
		t.Fatalf("observations = %#v, problems = %v; want the older build's record reported by path", observations, problems)
	}
	if err := UpdateExecutionRoleBySource(repo, "older-build", ExecutionRoleWarm); err == nil {
		t.Fatal("the older build's record was updated")
	}
	if err := EndExecution(repo, old); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != string(append(body, '\n')) {
		t.Fatalf("the older build's record changed: %q, %v", after, err)
	}
	if registries, err := ExecutionRegistryDirs(repo); err != nil || !slices.Contains(registries, fallback) {
		t.Fatalf("ExecutionRegistryDirs = %v, %v; want the old folder still fenced", registries, err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	record, err := BeginExecution(repo, ExecutionSpec{Kind: ExecutionInteractive, Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = EndExecution(repo, record) })
	if record.registry != executionDir(repo) {
		t.Fatalf("a new record went to %s, want the project's registry %s", record.registry, executionDir(repo))
	}
}

// A test binary that names no registry must fail, never fall back to the developer's real one
// under HOME: service-launch tests left tens of thousands of lock files there.
func TestExecutionRegistryRefusesATestBinaryWithoutItsOwnRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(TestExecutionRegistryRootEnv, "")
	repo := t.TempDir()
	if path, err := ServiceLaunchLockPath(repo); err == nil || !strings.Contains(err.Error(), TestExecutionRegistryRootEnv) {
		t.Fatalf("ServiceLaunchLockPath = %q, %v; want a refusal naming %s", path, err, TestExecutionRegistryRootEnv)
	}
	if unlock, err := LockServiceLaunch(context.Background(), repo, true); err == nil {
		unlock()
		t.Fatal("LockServiceLaunch locked without the test root")
	}
	if _, err := ExecutionRegistryDirs(repo); err == nil {
		t.Fatal("ExecutionRegistryDirs named the real registry")
	}
	if _, problems := Executions(repo); len(problems) == 0 {
		t.Fatal("Executions read the real registry without reporting the missing test root")
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatalf("the refused calls wrote under HOME: %v, %v", entries, err)
	}
}

// Only records belong in a registry, and anything else is reported with its path, so whoever
// reads the problem knows which file to remove. That includes the lock file that builds of
// September 2026 kept there, which docs/session-api.md tells a worker's operator how to remove.
func TestExecutionRegistryReportsEveryStrayEntryByPath(t *testing.T) {
	t.Setenv(TestExecutionRegistryRootEnv, t.TempDir())
	repo := t.TempDir()
	registries, err := ExecutionRegistryDirs(repo)
	if err != nil {
		t.Fatal(err)
	}
	fallback := registries[len(registries)-1]
	if err := os.MkdirAll(fallback, 0o700); err != nil {
		t.Fatal(err)
	}
	strays := []string{filepath.Join(fallback, ".service-launch.lock"), filepath.Join(fallback, "leftover.tmp")}
	for _, path := range strays {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, problems := Executions(repo)
	if len(problems) != len(strays) {
		t.Fatalf("problems = %v; want one per stray entry %v", problems, strays)
	}
	report := errors.Join(problems...).Error() // the directory lists entries in no fixed order
	for _, stray := range strays {
		if !strings.Contains(report, stray) {
			t.Errorf("problems = %v; want one naming %s", problems, stray)
		}
	}
}

// A role update writes its replacement beside the record before renaming it, and a box ends by
// removing its record. A scan that meets either one still reads the registry. Any other stray entry
// is still a problem.
func TestExecutionScanIgnoresARoleUpdateInFlightAndARecordEndedMidScan(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	workspace := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	begin := func() ExecutionRecord {
		t.Helper()
		record, err := BeginExecution(repo, ExecutionSpec{Kind: ExecutionInteractive, Workspace: workspace})
		if err != nil {
			t.Fatal(err)
		}
		return record
	}
	kept, ended := begin(), begin()
	t.Cleanup(func() { _ = EndExecution(repo, kept) })
	inFlight := filepath.Join(executionDir(repo), "."+kept.ID+".role-4242-1")
	if err := os.WriteFile(inFlight, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	previous := afterExecutionDirectoryRead
	t.Cleanup(func() { afterExecutionDirectoryRead = previous })
	// Coop's own EndExecution waits for the scan's lock, so the record goes the way an older binary
	// or a person would remove it, between the listing and the reads.
	afterExecutionDirectoryRead = func() {
		if err := os.Remove(filepath.Join(executionDir(repo), ended.ID+".json")); err != nil {
			t.Fatal(err)
		}
	}
	observations, problems := Executions(repo)
	if len(problems) != 0 {
		t.Fatalf("a role update in flight and a record ended during the scan were reported: %v", problems)
	}
	if len(observations) != 1 || observations[0].Record.ID != kept.ID {
		t.Fatalf("observations = %+v, want only %s", observations, kept.ID)
	}
	afterExecutionDirectoryRead = previous
	if err := UpdateExecutionRoleByPID(repo, os.Getpid(), ExecutionRoleWarm); err != nil {
		t.Fatalf("a role update beside an interrupted one = %v", err)
	}

	for _, stray := range []string{".role-4242-1", "." + kept.ID + ".role-", ".not-an-id.role-4242-1"} {
		path := filepath.Join(executionDir(repo), stray)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, problems := Executions(repo); len(problems) != 1 || !strings.Contains(problems[0].Error(), path) {
			t.Fatalf("problems for the stray entry %s = %v, want one naming it", stray, problems)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

// A reader lists the registry at any moment, also while a box starts. It finds a new record whole
// or not at all: one that had its name before its bytes once failed an editor session's provider
// switch with "<id>.json: EOF".
func TestExecutionRecordIsWrittenWholeBeforeItTakesItsName(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	workspace := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	var unpublished []string
	var written []byte
	previous := beforeExecutionPublished
	t.Cleanup(func() { beforeExecutionPublished = previous })
	beforeExecutionPublished = func() {
		if observations, problems := Executions(repo); len(observations) != 0 || len(problems) != 0 {
			t.Errorf("a reader before publication saw %+v and problems %v, want nothing yet", observations, problems)
		}
		entries, err := os.ReadDir(executionDir(repo))
		if err != nil {
			t.Error(err)
			return
		}
		for _, entry := range entries {
			unpublished = append(unpublished, entry.Name())
			if written, err = os.ReadFile(filepath.Join(executionDir(repo), entry.Name())); err != nil {
				t.Error(err)
			}
		}
	}
	record, err := BeginExecution(repo, ExecutionSpec{Kind: ExecutionInteractive, Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = EndExecution(repo, record) })
	beforeExecutionPublished = previous
	if len(unpublished) != 1 || unpublished[0] != "."+record.ID+executionNewSuffix {
		t.Fatalf("registry before publication = %v, want only the record's own unpublished file", unpublished)
	}
	if staged, err := decodeExecutionRecord(written); err != nil || staged.ID != record.ID {
		t.Fatalf("the unpublished file held %q (%v), want the whole record", written, err)
	}

	entries, err := os.ReadDir(executionDir(repo))
	if err != nil || len(entries) != 1 || entries[0].Name() != record.ID+".json" {
		t.Fatalf("registry after publication = %v, %v; want only %s.json", entries, err, record.ID)
	}
	path := filepath.Join(executionDir(repo), record.ID+".json")
	assertForkStatePerm(t, path, 0o600)
	if published, err := os.ReadFile(path); err != nil || string(published) != string(written) {
		t.Fatalf("published record = %q (%v), want the bytes written before publication %q", published, err, written)
	}
	// The reader refuses a record with a second name, so reading it back also shows it has one.
	if observations, problems := Executions(repo); len(problems) != 0 || len(observations) != 1 || observations[0].Record.ID != record.ID {
		t.Fatalf("after publication: %+v, problems %v", observations, problems)
	}
}

// Publication never replaces a record, and a refused one leaves nothing of its own behind.
func TestExecutionPublicationRefusesATakenNameAndRemovesItsFile(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	id := newExecutionID()
	if err := os.WriteFile(filepath.Join(dir, id+".json"), []byte("existing\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := publishExecutionRecord(root, id, []byte("replacement\n")); !errors.Is(err, os.ErrExist) {
		t.Fatalf("publishing over a taken name = %v, want os.ErrExist", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != id+".json" {
		t.Fatalf("folder after the refusal = %v, %v; want only the existing record", entries, err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, id+".json")); err != nil || string(got) != "existing\n" {
		t.Fatalf("existing record = %q, %v", got, err)
	}
}

// Two writers of one ID cannot both publish: the second finds the unpublished name held and leaves
// the first writer's file alone.
func TestExecutionPublicationLeavesAnotherWritersUnpublishedFile(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	id := newExecutionID()
	held := filepath.Join(dir, "."+id+executionNewSuffix)
	if err := os.WriteFile(held, []byte("first writer\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := publishExecutionRecord(root, id, []byte("second writer\n")); !errors.Is(err, os.ErrExist) {
		t.Fatalf("publishing beside another writer of the same ID = %v, want os.ErrExist", err)
	}
	if got, err := os.ReadFile(held); err != nil || string(got) != "first writer\n" {
		t.Fatalf("the first writer's unpublished file = %q, %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(dir, id+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a record was published anyway: %v", err)
	}
}

// A start killed before publication leaves its unpublished file behind. It holds no record and is
// no problem. Only that exact name is skipped: anything merely like it is still reported.
func TestExecutionScanSkipsOnlyAnExactUnpublishedRecordName(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	workspace := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	kept, err := BeginExecution(repo, ExecutionSpec{Kind: ExecutionInteractive, Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = EndExecution(repo, kept) })
	id := newExecutionID()
	if err := os.WriteFile(filepath.Join(executionDir(repo), "."+id+".new"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if observations, problems := Executions(repo); len(problems) != 0 || len(observations) != 1 || observations[0].Record.ID != kept.ID {
		t.Fatalf("with an unpublished record left behind: %+v, problems %v", observations, problems)
	}
	// The strays use an ID of their own: a name that differs from the skipped one only by case would
	// be that same file on a Mac. It has letters, so its upper-case form is another name.
	other := strings.Repeat("0a1b2c3d", 4)
	for _, stray := range []string{".new", other + ".new", "." + other + ".new-0123abcd", "." + other + ".new.json",
		"." + other + ".newer", "." + strings.ToUpper(other) + ".new", ".not-an-id.new"} {
		path := filepath.Join(executionDir(repo), stray)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, problems := Executions(repo); len(problems) != 1 || !strings.Contains(problems[0].Error(), stray) {
			t.Fatalf("problems for the stray entry %s = %v, want one naming it", stray, problems)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

// Boxes start and end while others list the registry, as two editor sessions in one checkout do.
// No reader may find the registry unreadable in between.
func TestExecutionRegistryStaysReadableWhileRecordsComeAndGo(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	workspace := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	// One record stays, so the folder is never empty and no start meets a pruned one.
	kept, err := BeginExecution(repo, ExecutionSpec{Kind: ExecutionInteractive, Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = EndExecution(repo, kept) })

	failures := make(chan error, 8)
	stop := make(chan struct{})
	var readers, writers sync.WaitGroup
	for range 2 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, problems := Executions(repo); len(problems) != 0 {
					failures <- errors.Join(problems...)
					return
				}
			}
		}()
	}
	for range 4 {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for range 50 {
				record, err := BeginExecution(repo, ExecutionSpec{Kind: ExecutionInteractive, Workspace: workspace})
				if err == nil {
					err = EndExecution(repo, record)
				}
				if err != nil {
					failures <- err
					return
				}
			}
		}()
	}
	writers.Wait()
	close(stop)
	readers.Wait()
	close(failures)
	for err := range failures {
		t.Errorf("the registry was unreadable while records came and went: %v", err)
	}
}

// A scan and a change of the registry never overlap. On btrfs a directory read skips a name renamed
// over while it runs, so a scan that ran beside a role update could miss a live box; the scan waits
// for the writer's lock and opens the folder it reads only then.
func TestExecutionScanWaitsForAWriterHoldingTheRegistry(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	workspace := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	kept, err := BeginExecution(repo, ExecutionSpec{Kind: ExecutionInteractive, Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = EndExecution(repo, kept) })
	root, err := openExecutionRegistry(repo, false)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	unlock, err := lockExecutionRegistry(root, syscall.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	scanned := make(chan int, 1)
	go func() {
		observations, _ := Executions(repo)
		scanned <- len(observations)
	}()
	select {
	case n := <-scanned:
		unlock()
		t.Fatalf("a scan finished while a writer held the registry (%d records)", n)
	case <-time.After(200 * time.Millisecond):
	}
	unlock()
	select {
	case n := <-scanned:
		if n != 1 {
			t.Fatalf("the scan after the writer let go found %d records, want 1", n)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the scan did not finish after the writer let go")
	}
	// An idle registry holds nobody up: a role update goes through at once.
	done := make(chan error, 1)
	go func() { done <- replaceExecutionRole(repo, kept, ExecutionRoleWarm) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a role update waited on an idle registry")
	}
}

// An editor session rewrites its box's record at every turn, by a rename over it, while others scan
// the registry. A scan in between must still return that box: one that missed it would let a fork
// be changed under a live box.
func TestExecutionScanNeverLosesARecordWhoseRoleIsUpdated(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	workspace := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	kept, err := BeginExecution(repo, ExecutionSpec{Kind: ExecutionInteractive, Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = EndExecution(repo, kept) })

	failures := make(chan error, 4)
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for range 2 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				observations, problems := Executions(repo)
				if len(problems) != 0 {
					failures <- errors.Join(problems...)
					return
				}
				if len(observations) != 1 || observations[0].Record.ID != kept.ID {
					failures <- fmt.Errorf("a scan returned %d records, want the one live record", len(observations))
					return
				}
			}
		}()
	}
	for i := range 400 {
		role := ExecutionRoleWarm
		if i%2 == 0 {
			role = ExecutionRoleActive
		}
		if err := replaceExecutionRole(repo, kept, role); err != nil {
			t.Errorf("role update %d: %v", i, err)
			break
		}
	}
	close(stop)
	readers.Wait()
	close(failures)
	for err := range failures {
		t.Errorf("while the record's role was updated: %v", err)
	}
}

// A record an older Linux build wrote names its process in a token shape this Coop no longer reads:
// it is refused by name, never read as malformed.
func TestExecutionRecordWithAnOldLinuxTokenIsRefusedByName(t *testing.T) {
	record := ExecutionRecord{Version: executionRecordVersion, ID: newExecutionID(), Kind: ExecutionInteractive,
		Role: ExecutionRoleActive, Workspace: "/work/project", PID: 4242, Token: "linux-proc-v1:boot:123",
		StartedAt: time.Now().UTC()}
	if err := validateExecutionRecord(record); err == nil || !strings.Contains(err.Error(), "Linux format") ||
		!strings.Contains(err.Error(), record.ID) {
		t.Fatalf("validateExecutionRecord = %v; want a refusal naming the old Linux format and the record", err)
	}
}

// A short box ID grows past the characters another box shares, so coop stop takes it as one box.
func TestShortExecutionIDGrowsPastASharedPrefix(t *testing.T) {
	var all []ExecutionObservation
	for _, id := range []string{"abcdef0123456789", "abcdef01ffff0000", "12345678aaaa0000", "1234"} {
		all = append(all, ExecutionObservation{Record: ExecutionRecord{ID: id}})
	}
	for id, want := range map[string]string{"abcdef0123456789": "abcdef012", "abcdef01ffff0000": "abcdef01f", "12345678aaaa0000": "12345678", "1234": "1234"} {
		if got := ShortExecutionID(id, all); got != want {
			t.Errorf("ShortExecutionID(%q) = %q, want %q", id, got, want)
		}
	}
}
