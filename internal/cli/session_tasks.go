package cli

import (
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/acpctl"
	"github.com/AndrewDryga/coop/internal/acpproxy"
	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/taskmcp"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// sessionTaskTools is the task-tools server an interactive agent box gets — an editor's `coop acp`
// box or a `coop <agent>` box in a plain checkout — so its agent changes task state the way a loop
// box does, without the coop CLI. Nothing is assigned to a session: its agent claims the task it
// works, and those claims bind to claimant, the host process that serves the session. A project
// with no task queue gets no tools, and so does one whose tools cannot be set up: the session is
// the work, the tools only help with it, so it starts without them and says why.
func (a *app) sessionTaskTools(repo, provider string, claimant int) box.TaskToolServer {
	server, err := newSessionTaskTools(a.cfg, repo, provider, claimant)
	if err != nil {
		ui.Warning("Task tools are unavailable in this session", err.Error(), "")
		return nil
	}
	return server
}

// sessionTaskClaimant reports whether a launch is an agent session that gets task tools, and the
// process its claims bind to. An editor child binds them to the supervisor that started it, which
// lives as long as the editor session while a child is replaced on a provider switch, a network
// refresh or a rebuild; a child run on its own binds them to itself, as `coop <agent>` does. Fork
// sessions, controller jobs, sign-in, model probes and plain commands get none.
func sessionTaskClaimant(spec box.RunSpec) (int, bool) {
	switch {
	case spec.ForkName != "", spec.ControllerJob, spec.Login, spec.ActivityRole == forkspace.ExecutionRoleProbe:
		return 0, false
	case spec.ActivityKind == forkspace.ExecutionACP && spec.SupervisorID != "":
		return os.Getppid(), true
	case spec.ActivityKind == forkspace.ExecutionACP, spec.ActivityKind == forkspace.ExecutionInteractive && spec.AgentCommand:
		return os.Getpid(), true
	}
	return 0, false
}

// sessionQueueRoots lists the task queues a session in repo works, and whether any of them exists.
func sessionQueueRoots(cfg *config.Config, repo string) (roots []string, found bool, err error) {
	queues, err := tasks.TaskQueues(cfg, repo, nil)
	if err != nil {
		return nil, false, err
	}
	roots = make([]string, len(queues))
	for i, queue := range queues {
		roots[i] = filepath.Join(repo, queue)
		if info, err := os.Stat(roots[i]); err == nil && info.IsDir() {
			found = true
		}
	}
	return roots, found, nil
}

func newSessionTaskTools(cfg *config.Config, repo, provider string, claimant int) (box.TaskToolServer, error) {
	roots, found, err := sessionQueueRoots(cfg, repo)
	if err != nil || !found {
		return nil, err
	}
	actor, err := tasks.SessionClaimActor(provider, claimant)
	if err != nil {
		return nil, err
	}
	// What the session's box runs, as a loop's lease records it, so coop tasks watch names the
	// session's claims and leases by it: cfg is set up for this session's provider and account.
	actor.Target = loop.RecordedTarget(cfg, agents.Target{Provider: provider, Accounts: []string{cfg.ActiveProfile(provider)}})
	server, err := taskmcp.New(taskmcp.Authority{
		Workspace: repo, QueueRoots: roots, Session: &actor,
		Owner: tasks.TaskLeaseOwner{PID: os.Getpid(), Provider: provider, Target: actor.Target},
	})
	if err != nil {
		return nil, err
	}
	return server, nil
}

// How long a reopened thread's claims wait for the supervisor that last served the thread to finish
// exiting, and how often that is checked. A restarting editor starts its new session while the old
// one is still stopping its boxes. One that outlives the wait is another live session, a second
// window on the project, and its claims are its own.
const (
	threadClaimsPoll = time.Second
	threadClaimsWait = 2 * time.Minute
)

// threadClaims moves a stopped editor session's task claims to the session that reopens one of its
// threads. A claim names the supervisor that served the session (sessionTaskClaimant) and cannot
// name the thread, since one task-tools server serves every thread of a box. So when the editor
// restarts, the supervisor that loads a thread takes over every claim of the one that last served
// it, once that one is provably gone: the agent comes back to tasks that are still its own, where
// they used to read as stopped, open to another agent's plain claim and the loop's pre-flight.
type threadClaims struct {
	cfg        *config.Config
	repo       string
	self       tasks.ClaimActor
	poll, wait time.Duration
	running    sync.WaitGroup // a test waits on it; the session never does
}

// followThreadClaims has bindings record this supervisor on every thread it saves and adopt the
// claims of the supervisor a reopened thread was last served by. A supervisor whose own identity
// cannot be read changes nothing: its boxes can make no claims either (SessionClaimActor).
func followThreadClaims(cfg *config.Config, repo string, bindings *acpctl.ThreadBindings) *threadClaims {
	self, err := tasks.SessionClaimActor("", os.Getpid())
	if err != nil {
		acpproxy.Trace("task claims will not follow reopened threads: %v", err)
		return nil
	}
	c := &threadClaims{cfg: cfg, repo: repo, self: self, poll: threadClaimsPoll, wait: threadClaimsWait}
	c.follow(bindings)
	return c
}

func (c *threadClaims) follow(bindings *acpctl.ThreadBindings) {
	bindings.ServedBy(acpctl.Supervisor{PID: c.self.PID, Start: c.self.StartToken}, func(from acpctl.Supervisor) {
		// In the background: the thread's load is answered whatever happens to its claims.
		c.running.Go(func() { c.adopt(tasks.ClaimActor{PID: from.PID, StartToken: from.Start}) })
	})
}

// adopt waits for from to be gone, then takes over its claims. A supervisor that is still running
// when the wait ends, or that this kernel cannot check, keeps its claims.
func (c *threadClaims) adopt(from tasks.ClaimActor) {
	if !from.Bound() {
		return
	}
	for deadline := time.Now().Add(c.wait); !from.Gone(); time.Sleep(c.poll) {
		if time.Now().After(deadline) {
			acpproxy.Trace("task claims of PID %d stay with it: it still runs, or cannot be checked from here", from.PID)
			return
		}
	}
	roots, found, err := sessionQueueRoots(c.cfg, c.repo)
	if err != nil || !found {
		if err != nil {
			acpproxy.Trace("task claims of PID %d were not taken over: %v", from.PID, err)
		}
		return
	}
	adopted, err := tasks.AdoptSessionClaims(roots, from, c.self)
	if err != nil {
		acpproxy.Trace("some task claims of PID %d were not taken over: %v", from.PID, err)
	}
	if len(adopted) > 0 {
		acpproxy.Trace("took over the task claims of PID %d, which last served a thread reopened here: %v", from.PID, adopted)
	}
}
