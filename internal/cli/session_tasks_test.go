package cli

import (
	"os"
	"os/exec"
	"path/filepath"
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
// held come along, through the real binding store and the real claim records. A thread made by
// session/new adopts nothing. A supervisor that still runs keeps its claims however long the new
// one waits, one that is still exiting gives them up once it is gone, and a queue that cannot be
// read leaves the load, and the claims, as they were.
func TestAReopenedThreadBringsItsTaskClaimsToTheNewSupervisor(t *testing.T) {
	repo, bindingsDir := t.TempDir(), filepath.Join(t.TempDir(), "bindings")
	root := filepath.Join(repo, ".agent", "tasks")
	cfg := &config.Config{}
	binding := acpproxy.SessionBinding{Provider: "codex", AdapterID: "11111111-1111-4111-8111-111111111111"}
	// oldSupervisor is a process that served thread, as its only session, and claimed task there.
	oldSupervisor := func(thread, task string) (tasks.ClaimActor, func()) {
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
		(&threadClaims{cfg: cfg, repo: repo, self: actor}).follow(store)
		store.Save(thread, binding) // session/new
		if err := os.MkdirAll(filepath.Join(root, tasks.StateTodo, task), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, tasks.StateTodo, task, "task.md"), []byte("# "+task+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		item, ok, err := tasks.CurrentTask(root, task)
		if err != nil || !ok {
			t.Fatalf("fixture task %s: %v", task, err)
		}
		if _, err := tasks.ClaimSessionTask(root, item, actor); err != nil {
			t.Fatalf("fixture claim %s: %v", task, err)
		}
		return actor, stop
	}
	// newSupervisor is this process, serving the same project after the editor restarted.
	newSupervisor := func(settings *config.Config, wait time.Duration) (*acpctl.ThreadBindings, *threadClaims) {
		t.Helper()
		store := acpctl.OpenThreadBindings(bindingsDir)
		claims := followThreadClaims(settings, repo, store)
		if claims == nil {
			t.Skip("no stable process identity on this platform")
		}
		claims.poll, claims.wait = 5*time.Millisecond, wait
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

	gone, stopGone := oldSupervisor("restarted", "moved")
	stopGone()
	store, claims := newSupervisor(cfg, 30*time.Second)
	store.Save("fresh", binding) // session/new in the new supervisor
	claims.running.Wait()
	if got := holder("moved"); got != gone.PID {
		t.Fatalf("a new thread moved the old supervisor's claim to PID %d", got)
	}
	reload(store, "restarted")
	claims.running.Wait()
	if got := holder("moved"); got != os.Getpid() {
		t.Fatalf("claim after the thread was reloaded names PID %d, want this supervisor, %d", got, os.Getpid())
	}
	if label, err := tasks.SessionClaimLabel(root, "moved", claims.self); err != nil || label != "yours" {
		t.Fatalf("the reloaded session's task reads %q, %v; want yours", label, err)
	}

	// Another window's supervisor still runs: its claims are its own when the wait ends.
	running, _ := oldSupervisor("open-elsewhere", "held")
	store, claims = newSupervisor(cfg, 100*time.Millisecond)
	start := time.Now()
	reload(store, "open-elsewhere")
	claims.running.Wait()
	if waited := time.Since(start); waited < 100*time.Millisecond {
		t.Fatalf("gave up on a running supervisor after %s, before the wait ended", waited)
	}
	if got := holder("held"); got != running.PID {
		t.Fatalf("a running supervisor's claim moved to PID %d", got)
	}

	// The old supervisor is still stopping its boxes when the new one loads the thread. The load
	// returns at once, and the claims follow when that supervisor is gone.
	exiting, stopExiting := oldSupervisor("restarting", "late")
	store, claims = newSupervisor(cfg, 30*time.Second)
	reload(store, "restarting")
	time.Sleep(50 * time.Millisecond)
	if got := holder("late"); got != exiting.PID {
		t.Fatalf("claim moved to PID %d while its supervisor still ran", got)
	}
	stopExiting()
	claims.running.Wait()
	if got := holder("late"); got != os.Getpid() {
		t.Fatalf("claim after the old supervisor exited names PID %d, want this supervisor, %d", got, os.Getpid())
	}

	// The queues cannot be listed: the thread still loads, and nothing is taken over.
	lost, stopLost := oldSupervisor("unreadable", "stays")
	stopLost()
	store, claims = newSupervisor(&config.Config{TasksFiles: []string{filepath.Join(t.TempDir(), "elsewhere")}}, 30*time.Second)
	reload(store, "unreadable")
	claims.running.Wait()
	if got := holder("stays"); got != lost.PID {
		t.Fatalf("claim moved to PID %d with no readable queue", got)
	}
}
