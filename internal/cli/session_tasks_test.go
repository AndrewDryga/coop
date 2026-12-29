package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/acpctl"
	"github.com/AndrewDryga/coop/internal/acpproxy"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/taskmcp"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// An agent session gets task tools only in a project with a task queue, bound to the process that
// serves it; what cannot be set up is an error the launch reports as a warning, never a server
// whose claims would bind to nothing.
func TestSessionTaskToolsServeAProjectWithAQueue(t *testing.T) {
	repo := t.TempDir()
	cfg := &config.Config{}
	if server, err := newSessionTaskTools(cfg, repo, "claude", os.Getpid()); err != nil || server != nil {
		t.Fatalf("a folder with no task queue = %v, %v; want no tools", server, err)
	}
	if err := tasks.ScaffoldStateDirs(filepath.Join(repo, ".agent", "tasks")); err != nil {
		t.Fatal(err)
	}
	server, err := newSessionTaskTools(cfg, repo, "claude", os.Getpid())
	if err != nil || server == nil {
		t.Fatalf("a project with a queue = %v, %v; want a session server", server, err)
	}
	authority := server.(*taskmcp.Server).Authority()
	if authority.Session == nil || !authority.Session.Bound() || authority.Session.PID != os.Getpid() || authority.Session.Label != "claude" ||
		authority.Workspace != repo || authority.Assigned != "" || authority.ProposalOutbox != "" {
		t.Fatalf("session authority = %+v", authority)
	}
	// Its claims and leases name the target the session's box runs, as a loop's leases do.
	cfg.SetActiveProfile("claude", "work")
	cfg.SetTargetModel("claude", "opus")
	cfg.SetTargetEffort("claude", "high")
	server, err = newSessionTaskTools(cfg, repo, "claude", os.Getpid())
	if err != nil || server == nil {
		t.Fatalf("a session with a target = %v, %v", server, err)
	}
	if authority := server.(*taskmcp.Server).Authority(); authority.Session.Target != "claude:opus/high@work" || authority.Owner.Target != "claude:opus/high@work" {
		t.Fatalf("session target = %q, lease target = %q, want claude:opus/high@work", authority.Session.Target, authority.Owner.Target)
	}
	if _, err := newSessionTaskTools(cfg, repo, "claude", 0); err == nil {
		t.Fatal("a claimant with no process identity must fail setup, not bind claims to nothing")
	}
	cfg.TasksFiles = []string{filepath.Join(t.TempDir(), "elsewhere")}
	if _, err := newSessionTaskTools(cfg, repo, "claude", os.Getpid()); err == nil {
		t.Fatal("a queue outside the project must fail setup")
	}
}

// Only agent sessions get task tools, and an editor child binds its claims to the supervisor that
// started it — the process that outlives a provider switch — never to itself.
func TestSessionTaskClaimantPicksSessionsAndTheirOwner(t *testing.T) {
	for name, tc := range map[string]struct {
		spec box.RunSpec
		want int
		ok   bool
	}{
		"editor child":        {box.RunSpec{ActivityKind: forkspace.ExecutionACP, SupervisorID: "s"}, os.Getppid(), true},
		"warm editor child":   {box.RunSpec{ActivityKind: forkspace.ExecutionACP, SupervisorID: "s", ActivityRole: forkspace.ExecutionRoleWarm}, os.Getppid(), true},
		"unsupervised editor": {box.RunSpec{ActivityKind: forkspace.ExecutionACP}, os.Getpid(), true},
		"agent session":       {box.RunSpec{ActivityKind: forkspace.ExecutionInteractive, AgentCommand: true}, os.Getpid(), true},
		"plain command":       {box.RunSpec{ActivityKind: forkspace.ExecutionInteractive}, 0, false},
		"sign-in":             {box.RunSpec{ActivityKind: forkspace.ExecutionInteractive, AgentCommand: true, Login: true}, 0, false},
		"fork editor child":   {box.RunSpec{ActivityKind: forkspace.ExecutionForkACP, ForkName: "f", SupervisorID: "s"}, 0, false},
		"fork agent session":  {box.RunSpec{ActivityKind: forkspace.ExecutionForkInteractive, ForkName: "f", AgentCommand: true}, 0, false},
		"controller job":      {box.RunSpec{ActivityKind: forkspace.ExecutionACP, SupervisorID: "s", ControllerJob: true}, 0, false},
		"model probe":         {box.RunSpec{ActivityKind: forkspace.ExecutionACP, SupervisorID: "s", ActivityRole: forkspace.ExecutionRoleProbe}, 0, false},
		"loop debug shell":    {box.RunSpec{ActivityKind: forkspace.ExecutionLocalLoop}, 0, false},
	} {
		if got, ok := sessionTaskClaimant(tc.spec); got != tc.want || ok != tc.ok {
			t.Errorf("%s: sessionTaskClaimant = %d, %t; want %d, %t", name, got, ok, tc.want, tc.ok)
		}
	}
}

// The supervisor removes a killed child's channel volume by the name it chose, waiting while the
// child's helper still mounts it, and does not wait on a volume that was never made.
func TestRemoveACPTaskChannelWaitsForTheHelperToLetGo(t *testing.T) {
	dir := t.TempDir()
	volume, tries := filepath.Join(dir, "volume"), filepath.Join(dir, "tries")
	if err := os.WriteFile(volume, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "runtime")
	body := "#!/bin/sh\ncase \"$1 $2\" in\n" +
		"\"volume inspect\") [ \"$3\" = coop-tasks-0123456789abcdef ] && [ -e '" + volume + "' ] ;;\n" +
		"\"volume rm\") n=$(cat '" + tries + "' 2>/dev/null || echo 0); n=$((n+1)); echo $n > '" + tries + "'\n" +
		"  [ \"$n\" -ge 3 ] || { echo 'volume is in use' >&2; exit 1; }\n  rm -f '" + volume + "' ;;\n" +
		"*) exit 1 ;;\nesac\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: &config.Config{}, rt: runtime.Runtime{Name: script}, rtSet: true}
	a.removeACPTaskChannel("coop-tasks-0123456789abcdef")
	if _, err := os.Stat(volume); !os.IsNotExist(err) {
		t.Fatalf("the volume outlived its helper: %v", err)
	}
	start := time.Now()
	a.removeACPTaskChannel("coop-tasks-fedcba9876543210")
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("waited %s on a volume that was never made", waited)
	}
}

// An editor restarted: its new supervisor reloads a thread, and the task claims the old supervisor
// held come along, through the real binding store and the real claim records, with a note in each
// task's log.md. A thread made by session/new adopts nothing. A supervisor that still runs keeps
// its claims for as long as it runs and gives them up once it is gone, however late. One waiter
// and one read of the queues serve every thread of a supervisor. A claim a held lease kept back
// follows once the lease ends, unless meanwhile it stopped being the old supervisor's. A
// supervisor that stops ends its waiters, and a queue that cannot be read leaves the load, and the
// claims, as they were.
func TestAReopenedThreadBringsItsTaskClaimsToTheNewSupervisor(t *testing.T) {
	repo, bindingsDir := t.TempDir(), filepath.Join(t.TempDir(), "bindings")
	root := filepath.Join(repo, ".agent", "tasks")
	cfg := &config.Config{}
	binding := acpproxy.SessionBinding{Provider: "codex", AdapterID: "11111111-1111-4111-8111-111111111111"}
	current := func(task string) tasks.Item {
		t.Helper()
		item, ok, err := tasks.CurrentTask(root, task)
		if err != nil || !ok {
			t.Fatalf("fixture task %s: %v", task, err)
		}
		return item
	}
	// claim has actor claim a new task through the box's task tools.
	claim := func(actor tasks.ClaimActor, task string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(root, tasks.StateTodo, task), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, tasks.StateTodo, task, "task.md"), []byte("# "+task+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := tasks.ClaimSessionTask(root, current(task), actor); err != nil {
			t.Fatalf("fixture claim %s: %v", task, err)
		}
	}
	// oldSupervisor is a process that served threads and claimed task in one of them.
	oldSupervisor := func(task string, threads ...string) (tasks.ClaimActor, func()) {
		t.Helper()
		process := exec.Command("sleep", "60")
		if err := process.Start(); err != nil {
			t.Skipf("cannot start a process to stand for a supervisor: %v", err)
		}
		stopped := false
		stop := func() {
			if !stopped {
				stopped = true
				_ = process.Process.Kill()
				_ = process.Wait()
			}
		}
		t.Cleanup(stop)
		actor, err := tasks.SessionClaimActor("codex", process.Process.Pid)
		if err != nil {
			t.Skipf("no stable process identity on this platform: %v", err)
		}
		store := acpctl.OpenThreadBindings(bindingsDir)
		(&threadClaims{ctx: t.Context(), cfg: cfg, repo: repo, self: actor}).follow(store)
		for _, thread := range threads {
			store.Save(thread, binding) // session/new
		}
		claim(actor, task)
		return actor, stop
	}
	// newSupervisor is this process, serving the same project after the editor restarted, until
	// ctx ends. It checks an old supervisor every 5 ms, and every 20 ms once 60 ms have passed.
	newSupervisor := func(ctx context.Context, settings *config.Config) (*acpctl.ThreadBindings, *threadClaims) {
		t.Helper()
		store := acpctl.OpenThreadBindings(bindingsDir)
		claims := followThreadClaims(ctx, settings, repo, store)
		if claims == nil {
			t.Skip("no stable process identity on this platform")
		}
		claims.poll, claims.slowPoll, claims.fastFor = 5*time.Millisecond, 20*time.Millisecond, 60*time.Millisecond
		return store, claims
	}
	reload := func(store *acpctl.ThreadBindings, thread string) {
		t.Helper()
		if got, ok := store.Lookup(thread); !ok || got != binding { // session/load
			t.Fatalf("binding of %s = %+v, %v", thread, got, ok)
		}
		store.Save(thread, binding) // the load succeeded
	}
	holder := func(task string) int {
		t.Helper()
		record, owned, err := tasks.ReadTaskOwnerRecord(root, task)
		if err != nil || !owned {
			t.Fatalf("claim on %s = %t, %v; want it kept", task, owned, err)
		}
		return record.ActorPID
	}
	// movedHere waits until the claim on task names this supervisor, or fails the test.
	movedHere := func(task string) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); holder(task) != os.Getpid(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the claim on %s never moved to this supervisor", task)
			}
		}
	}
	// settled waits for every waiter of claims to end, and fails the test if one does not.
	settled := func(claims *threadClaims) {
		t.Helper()
		done := make(chan struct{})
		go func() { claims.running.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("a waiter for an old supervisor never ended")
		}
	}

	gone, stopGone := oldSupervisor("moved", "restarted")
	stopGone()
	store, claims := newSupervisor(t.Context(), cfg)
	store.Save("fresh", binding) // session/new in the new supervisor
	settled(claims)
	if got := holder("moved"); got != gone.PID {
		t.Fatalf("a new thread moved the old supervisor's claim to PID %d", got)
	}
	reload(store, "restarted")
	settled(claims)
	if got := holder("moved"); got != os.Getpid() {
		t.Fatalf("claim after the thread was reloaded names PID %d, want this supervisor, %d", got, os.Getpid())
	}
	if label, err := tasks.SessionClaimLabel(root, "moved", claims.self); err != nil || label != "yours" {
		t.Fatalf("the reloaded session's task reads %q, %v; want yours", label, err)
	}
	note := fmt.Sprintf("- The editor session restarted, so the claim by codex moved from its old process (PID %d) to its new one (PID %d)\n", gone.PID, os.Getpid())
	if log, err := os.ReadFile(filepath.Join(root, tasks.StateInProgress, "moved", "log.md")); err != nil || !strings.Contains(string(log), note) {
		t.Fatalf("log.md of the adopted task = %q, %v; want the note %q", log, err, note)
	}

	// The old supervisor is still stopping its boxes when the new one loads the thread. The load
	// returns at once, and the claims follow when that supervisor is gone.
	exiting, stopExiting := oldSupervisor("late", "restarting")
	store, claims = newSupervisor(t.Context(), cfg)
	reload(store, "restarting")
	time.Sleep(30 * time.Millisecond)
	if got := holder("late"); got != exiting.PID {
		t.Fatalf("claim moved to PID %d while its supervisor still ran", got)
	}
	stopExiting()
	settled(claims)
	if got := holder("late"); got != os.Getpid() {
		t.Fatalf("claim after the old supervisor exited names PID %d, want this supervisor, %d", got, os.Getpid())
	}

	// Another window's supervisor runs on, past the first, quick checks. Its claims are its own
	// for as long as it runs, and no wait ends before it does: they follow whenever it exits.
	slow, stopSlow := oldSupervisor("held", "open-elsewhere")
	store, claims = newSupervisor(t.Context(), cfg)
	reload(store, "open-elsewhere")
	time.Sleep(claims.fastFor + 5*claims.slowPoll)
	if got := holder("held"); got != slow.PID {
		t.Fatalf("a running supervisor's claim moved to PID %d", got)
	}
	stopSlow()
	settled(claims)
	if got := holder("held"); got != os.Getpid() {
		t.Fatalf("claim of a supervisor that exited late names PID %d, want this supervisor, %d", got, os.Getpid())
	}

	// Three threads of one old supervisor reopen here, the last long after its claims moved: one
	// waiter serves them all, and the queues are read once.
	several, stopSeveral := oldSupervisor("shared", "first", "second", "third")
	store, claims = newSupervisor(t.Context(), cfg)
	reads := tasks.TaskTreeReads()
	reload(store, "first")
	reload(store, "second")
	stopSeveral()
	settled(claims)
	reload(store, "third")
	settled(claims)
	if got := tasks.TaskTreeReads() - reads; got != 1 {
		t.Fatalf("three threads of one old supervisor read the queues %d times, want once", got)
	}
	if got := holder("shared"); got != os.Getpid() {
		t.Fatalf("claim of PID %d names PID %d after its threads reopened, want this supervisor, %d", several.PID, got, os.Getpid())
	}

	// Somebody holds a lease on one of the old supervisor's tasks when its claims move, as a holder
	// bound to its claim can for a moment after it exits. The first pass takes the other claim and
	// leaves that one, as tasks_claim would be refused there; the checks after it leave it while the
	// lease is held, and take it once the lease ends.
	leasing, stopLeasing := oldSupervisor("leased", "while-leased")
	claim(leasing, "unleased") // read after leased, so its move shows the first pass went by
	lease, _, err := tasks.TryTaskLease(root, current("leased"), testLeaseOwner())
	if err != nil || lease == nil {
		t.Fatalf("fixture lease: %v", err)
	}
	defer lease.Release()
	stopLeasing()
	store, claims = newSupervisor(t.Context(), cfg)
	reload(store, "while-leased")
	movedHere("unleased")
	time.Sleep(claims.fastFor + 2*claims.slowPoll)
	if got := holder("leased"); got != leasing.PID {
		t.Fatalf("a claim moved to PID %d while somebody held its task's lease", got)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	settled(claims)
	if got := holder("leased"); got != os.Getpid() {
		t.Fatalf("claim after the lease ended names PID %d, want this supervisor, %d", got, os.Getpid())
	}
	note = fmt.Sprintf("- The editor session restarted, so the claim by codex moved from its old process (PID %d) to its new one (PID %d)\n", leasing.PID, os.Getpid())
	if log, err := os.ReadFile(filepath.Join(root, tasks.StateInProgress, "leased", "log.md")); err != nil || !strings.Contains(string(log), note) {
		t.Fatalf("log.md of the task adopted after its lease = %q, %v; want the note %q", log, err, note)
	}

	// A claim the lease holds back stops being the old supervisor's before the lease ends: here
	// pre-flight released it. The waiter lets it be and ends, and nothing claims the task again.
	releasing, stopReleasing := oldSupervisor("dropped", "while-dropped")
	claim(releasing, "free")
	lease, _, err = tasks.TryTaskLease(root, current("dropped"), testLeaseOwner())
	if err != nil || lease == nil {
		t.Fatalf("fixture lease: %v", err)
	}
	defer lease.Release()
	stopReleasing()
	store, claims = newSupervisor(t.Context(), cfg)
	reload(store, "while-dropped")
	movedHere("free")
	if released, err := tasks.ReleaseGoneOwners(t.Context(), t.TempDir(), []string{root}); err != nil || !slices.Equal(released, []string{"dropped"}) {
		t.Fatalf("pre-flight released %v, %v; want [dropped]", released, err)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	settled(claims)
	if _, owned, err := tasks.ReadTaskOwnerRecord(root, "dropped"); err != nil || owned {
		t.Fatalf("a claim released while its lease was held is back: %t, %v", owned, err)
	}

	// This supervisor stops while the old one still runs: its waiter ends with it and takes nothing,
	// then or later.
	outlives, stopOutlives := oldSupervisor("kept", "outlived")
	ctx, shutDown := context.WithCancel(t.Context())
	store, claims = newSupervisor(ctx, cfg)
	reload(store, "outlived")
	shutDown()
	settled(claims)
	stopOutlives()
	time.Sleep(30 * time.Millisecond)
	if got := holder("kept"); got != outlives.PID {
		t.Fatalf("a supervisor that stopped still moved a claim, to PID %d", got)
	}

	// The queues cannot be listed: the thread still loads, and nothing is taken over.
	lost, stopLost := oldSupervisor("stays", "unreadable")
	stopLost()
	store, claims = newSupervisor(t.Context(), &config.Config{TasksFiles: []string{filepath.Join(t.TempDir(), "elsewhere")}})
	reload(store, "unreadable")
	settled(claims)
	if got := holder("stays"); got != lost.PID {
		t.Fatalf("claim moved to PID %d with no readable queue", got)
	}
}
