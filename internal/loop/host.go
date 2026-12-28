// Package loop is coop's unattended work engine — what `coop loop` and a fork's worker actually
// run. One Run drains a repo's task queues: a work iteration per task, an optional between-task
// audit, and signoff rounds at the end, rotating targets on a rate limit, watching each provider
// for silence, decoding its stream JSON into the live bar, and recording every stage's telemetry.
//
// internal/cli keeps the COMMAND — argv to preset, target, peers, queues, rotation, and image
// (loop_cmd.go, fork_cmd.go) — and this package owns the RUN. That is the seam internal/forkctl
// draws one level down: cli owns LAUNCH, the extracted package owns what happens after. The
// engine's terminal output is a multi-hour incremental render (the sticky live bar with the
// agent's own output scrolling above it), so this package paints directly through internal/ui
// rather than returning data for a caller to print.
package loop

import (
	"context"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"syscall"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// The package's API is New, Host, Preparation, Control, RunSpec, Run, WorkspaceCost,
// LoopInterruptedExitCode, NoActionableTasks, RequireHead, RecordedTarget, CandidateReviewSpec and
// CandidateReviewFindings. Five more names are exported for ONE reason — StageRecord, PeerRecord,
// ReadPeerRecords, IterationCommand, LoopWorkPrompt: internal/cli's scripted process e2e suite
// asserts the loop's observable contract (the argv it builds, the prompt it sends, the telemetry
// rows it writes), and those tests are welded to the shared process harness that also serves the
// fork/consult/delegate/preset e2e families, so they cannot move here. No production code outside
// this package reads those five. See .agent/kb/provider-scripted-e2e.md.

// Host is what the loop needs from the CLI that owns the process and cannot own itself. All three
// are shared with commands outside the loop, which is exactly why they stay in internal/cli.
//
// Every field is optional and a zero Host is usable — a test that drives a pure part of the engine
// gets a harmless no-op default, the same contract tasks.Host, acpctl.Host, sessionsvc.Host and
// forkctl.Host document. Host carries BEHAVIOR only: the running coop's version is immutable data
// that -ldflags pins to internal/cli, so New takes it as a value instead.
type Host struct {
	// SweepOrphanBoxes reaps this repo's boxes whose supervising coop is dead. internal/cli owns
	// the once-per-process cache that fork starts and `coop build` share, so the loop
	// asks rather than sweeping the same repo again.
	SweepOrphanBoxes func(repo string) Preparation

	// SignUnpushed signs base..HEAD with the host key from its first unsigned commit, never
	// rewriting pushed history, and returns how many commits it rewrote. It needs cli's ref-update
	// test seam, and is also `coop sign` and the interactive box-exit path.
	SignUnpushed func(repo, base string) (int, error)
	SignWorker   func(repo, base string, plan tasks.PendingReviewPlan) (int, error)

	// BuildRotation expands a target ladder against the signed-in accounts. Ladder expansion is
	// credential policy shared with `coop acp` and `coop fork`, not loop material; the loop asks
	// only for a review stage's own rotation.
	BuildRotation func(agent string, rungs []agents.Target) (*ladder.Rotation, error)
}

// Preparation is verified cleanup performed before a loop begins. Counts are successful
// removals/recoveries only; failures remain best-effort diagnostics on their owning commands.
type Preparation struct {
	RemovedBoxes, RemovedServices, RemovedNetworks, RecoveredFilteredRuns int
}

func (h Host) sweepOrphanBoxes(repo string) Preparation {
	if h.SweepOrphanBoxes == nil {
		return Preparation{}
	}
	return h.SweepOrphanBoxes(repo)
}

func (h Host) signUnpushed(repo, base string) (int, error) {
	if h.SignUnpushed == nil {
		return 0, nil
	}
	return h.SignUnpushed(repo, base)
}

func (h Host) buildRotation(agent string, rungs []agents.Target) (*ladder.Rotation, error) {
	if h.BuildRotation == nil {
		return nil, nil
	}
	return h.BuildRotation(agent, rungs)
}

// Control is the loop engine bound to one command's config, container runtime, and host. Every
// caller builds one per invocation and runs exactly one loop on it, so the per-run state below has
// the same lifetime it had as a field on internal/cli's app struct — with the difference that
// nothing outside this package can see it now.
type Control struct {
	cfg     *config.Config
	rt      runtime.Runtime
	version string // the running coop's version, stamped into every telemetry stage record
	host    Host

	// The run in flight, bound by Run. preset and forkOwner are RunSpec values the iteration
	// needs deep in the call graph; runID/streamSeq/streamOff are the engine's own stream-trace
	// bookkeeping.
	preset         *preset.Preset
	forkOwner      string
	forkGeneration string
	publishReview  ReviewPublisher
	activityRepo   string
	activityKind   forkspace.ExecutionKind
	activityTask   *forkspace.ExecutionTaskRef
	forkWorker     bool
	proposalOutbox string
	logMarks       func(task string)
	runID          string // names the run's telemetry files under .agent/runs
	peerFile       *os.File
	peerLedger     bool   // Run created .agent/runs/<runID>.peers.jsonl, so consult boxes get COOP_RUN_ID
	finalMessage   string // the last attempt's final agent message, from the provider's message events
	streamSeq      int    // streaming box attempt sequence within runID
	streamOff      bool   // an open failure disables best-effort tracing for the rest of the run
	reuseServices  bool   // the current work box may inspect the unchanged run-owned stack without another Compose up
	startRecorded  bool   // the first box launch has created the start record coop eval asked for (or tried to)
	// usage totals the stages this run finished (recordStage), nil before the first, so each next
	// box's facts can show it in coop status. usageMu guards it: stages may end side by side.
	usage   *forkspace.RunUsage
	usageMu sync.Mutex

	// workGuard hears each work box's filesystem report, so the loop knows which files that box
	// could not write (gate_uncommitted.go). nil outside Run.
	workGuard *hostFileGuard

	// loopNote is what coop tasks watch reads about this run beside its leases: a stop, a limit wait.
	loopNote *tasks.LoopNote
	// atCapacity is, by target, whether the target's last limit was the provider's capacity.
	atCapacity map[string]bool

	// capture is the run's frozen network policy, admitted ONCE at the top of Run
	// (nil outside filtered mode); net accumulates what each box could not reach.
	capture *box.CapturedEgress
	// repairCapture is what a review format repair runs under when capture reaches the project's
	// services: that box mounts no project, so it cannot start them. It has none of the project's
	// rules or the person's flags and is admitted beside capture; nil when a repair can run under capture itself.
	repairCapture *box.CapturedEgress
	net           *networkLog
	// boxRun indirects box.Run so the engine's own suite can prove what every
	// stage's launch carries without a container runtime. nil in production.
	boxRun func(box.RunSpec) (int, error)
	// Live account tests supervise attempts before the worker switches to its leased checkout.
	beforeAttempt func(spec *box.RunSpec, localWorker bool) context.CancelFunc
	// Tests can interrupt the handoff after finalization, before the receipt.
	beforeLocalReceipt func() error
}

// usageSoFar is a copy of the run's usage total, nil before a stage finished.
func (c *Control) usageSoFar() *forkspace.RunUsage {
	c.usageMu.Lock()
	defer c.usageMu.Unlock()
	if c.usage == nil {
		return nil
	}
	usage := *c.usage
	if usage.ReportedCostUSD != nil {
		cost := *usage.ReportedCostUSD
		usage.ReportedCostUSD = &cost
	}
	return &usage
}

// addUsage counts a finished stage's result into the run's total. The cost counts only when the
// provider reported one, so a run on a provider that never does shows no cost rather than $0.
func (c *Control) addUsage(res *iterResult) {
	if res == nil {
		return
	}
	c.usageMu.Lock()
	defer c.usageMu.Unlock()
	if c.usage == nil {
		c.usage = &forkspace.RunUsage{}
	}
	c.usage.TokensIn += res.InTok
	c.usage.TokensOut += res.OutTok
	if validReportedCost(res.ReportedCostUSD) || res.CostUSD > 0 {
		cost := res.CostUSD
		if c.usage.ReportedCostUSD != nil {
			cost += *c.usage.ReportedCostUSD
		}
		c.usage.ReportedCostUSD = &cost
	}
}

// admitRepair admits the capture a review format repair needs of its own, only when the run's reaches
// the project's services. It is frozen beside the run's, for the same reason.
func admitRepair(grantsServices func() (bool, error), admit func() (*box.CapturedEgress, error)) (*box.CapturedEgress, error) {
	services, err := grantsServices()
	if err != nil || !services {
		return nil, err
	}
	return admit()
}

// runAttemptBox launches one of this run's boxes. Every loop launch goes through here,
// which is what makes "admit once, run many" a property of the code rather than
// a convention: the frozen capture and the report hook are attached in ONE place,
// and so is the start record coop eval reads.
func (c *Control) runAttemptBox(spec box.RunSpec, recovery iterationRecovery) (int, error) {
	spec.CapturedEgress = c.capture
	if spec.FormatCorrection && c.repairCapture != nil {
		spec.CapturedEgress = c.repairCapture
	}
	spec.OnNetworkReport = c.net.record
	spec.ReuseServices = spec.ReuseServices || c.reuseServices
	spec.ActivityUsage = c.usageSoFar()
	if path := c.cfg.EvalLoopStartedFile; path != "" {
		launch := spec.OnRuntimeLaunch
		spec.OnRuntimeLaunch = func() {
			c.recordStart(path)
			if launch != nil {
				launch()
			}
		}
	}
	if c.beforeAttempt != nil {
		cancel := c.beforeAttempt(&spec, recovery.worker.localWorker())
		defer cancel()
	}
	if recovery.worker != nil {
		if !spec.Batch {
			return recovery.worker.debug(c, spec)
		}
		return recovery.worker.run(c, spec)
	}
	if recovery.review != nil {
		return recovery.review.run(c, spec)
	}
	if attempt := recovery.rebase; attempt != nil {
		if attempt.pass.CheckOnly {
			return c.runRebaseCheck(spec, attempt.pass)
		}
		return c.runRebaseResolver(spec, attempt)
	}
	if c.boxRun != nil {
		return c.boxRun(spec)
	}
	return box.Run(c.cfg, c.rt, spec)
}

// recordStart creates the file coop eval named, once, when the run's first box reaches its runtime
// launch: after host setup, right before the container starts. A loop that stops before that — no
// queue, no image, no runtime, no signed-in account — exits 1 just like a run that left work, and
// the missing file is how eval tells the two apart. Eval puts the file beside the trial workspace,
// outside every box mount, so the agent under test can neither create nor remove it. A failure only
// warns: the box still runs, and eval records the trial as never started, an error rather than a
// grade.
func (c *Control) recordStart(path string) {
	if c.startRecorded {
		return
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err == nil {
		err = f.Close()
	}
	if err != nil {
		ui.Warn("Could not save the start record coop eval asked for: %v", err)
		return // the next box tries again
	}
	c.startRecorded = true
}

// New binds the engine to the caller's config, its runtime as detected so far, the running coop's
// version (pinned to internal/cli by -ldflags, so it has to be passed in), and the host callbacks.
func New(cfg *config.Config, rt runtime.Runtime, version string, host Host) *Control {
	return &Control{cfg: cfg, rt: rt, version: version, host: host}
}

// RunSpec is one loop run's inputs: what to work, who works it, and the caps. It is also where a
// fork's container owner arrives.
type RunSpec struct {
	// PublishReview carries only the active controller’s authority for this assignment.
	PublishReview ReviewPublisher
	PublishWorker WorkerPublisher
	Repo          string // the checkout the loop works (a fork loop passes its own worktree)
	Image         string // the box image, already resolved for Repo
	Agent         string // the lead provider for the first iteration; a rotation may swap it

	ForkName       string // the fork's name, "" for a local loop
	ForkOwner      string // repo-scoped runtime owner label for a fork's boxes, "" for a local loop
	ForkGeneration string // immutable fork incarnation, "" for a local loop
	ForkWorker     bool   // true only in the detached fork worker process

	// ActivityRepo remains the canonical project when Repo is an isolated fork checkout. The
	// optional exact task binding lets the project-wide snapshot join this box to its assignment.
	ActivityRepo string
	ActivityKind forkspace.ExecutionKind
	ActivityTask *forkspace.ExecutionTaskRef
	// ProposalOutbox is a repo-relative, execution-local JSON outbox for discovered work. It is
	// empty for ordinary loops, whose assigned queue remains canonical and directly writable.
	ProposalOutbox string

	Rotation *ladder.Rotation // the work stage's target ladder, already expanded
	Queues   []string         // repo-relative task queue dirs to drain
	Preset   *preset.Preset   // the run's loaded preset, "" roles when nil
	Peers    []agents.Target  // consult peers each iteration may call
	Sink     io.Writer        // extra copy of the agent's output (a fork's log), nil for none
	// MarkLog, when set, records where each part of the run's output begins in the log that keeps
	// it (forkspace.AttemptMarker): the task's id at each task attempt's banner, "" where the run, a
	// review or the closing report begins. Nil when no log keeps the output.
	MarkLog func(task string)

	// Continue is the exact command that resumes THIS run, quoted by every report that tells the
	// reader how to carry on ("coop loop claude", "coop fork myfork claude --loop"). The launch owns
	// it: only the caller knows which spelling the user actually typed.
	Continue string

	DebugOnFail bool     // open a shell in the box after a failed iteration
	Preflight   bool     // run the pre-flight probe before the first work iteration
	MaxTasks    int      // stop after this many settled tasks, 0 for the whole queue
	OnlyTasks   []string // work only these tasks, in this order, then pause as MaxTasks does
	ReviewTasks []string // explicitly import these receipt-valid archived tasks into final review
	// ReviewOnly settles the pending final review, rework of the tasks it reopens included, and
	// stops: the run takes no other task and runs no pre-flight. With no review pending it needs no
	// image and starts no box.
	ReviewOnly bool
	// RereadReviewPrompts gives a pending final review whose stored signoff.prompt or verify.prompt
	// cannot fit a box the one in .agent/loop.yaml, for this run only: the stored plan keeps its
	// own. A person sets it (coop loop --reread-prompts at a terminal).
	RereadReviewPrompts bool
	// CandidateReview runs one read-only, exact fork-generation signoff over the supplied queue
	// projections and returns only after a strict all-subject receipt. It never imports generic
	// pending-review authority or reopens a task; the caller durably authorizes the candidate ID.
	CandidateReview *CandidateReviewSpec
	// Rebase runs one write-capable pass whose agent rebases the fork's reviewed candidate onto the
	// parent commit its merge conflicted with and resolves the conflict. It holds no task; the caller
	// checks the result and sends it to a new candidate review.
	Rebase *RebaseSpec
	// StopRequested, when set, is set too when a stop signal asks this run to stop. A fork loop
	// shares one across its passes, so a first Ctrl-C during one pass also stops the passes after it.
	StopRequested *atomic.Bool

	// Network is this launch's --egress/--allow-domain/--egress-rules. It is
	// HOST-side input, resolved once at the start of the run: every iteration,
	// review and pre-flight box then launches under the same frozen policy.
	Network box.NetworkAdmission
}

// CandidateReviewSpec binds a provider review to the host-frozen candidate snapshot. The task IDs
// name the exact projection archives visible through RunSpec.Queues.
type CandidateReviewSpec struct {
	CandidateID   string
	Head          string
	Tree          string
	Round         uint64
	PreviousRound uint64
	TaskIDs       []string
	// RebasedOnto is the parent commit this round's work was rebased onto after the previous round's
	// merge conflicted, "" when it was not.
	RebasedOnto string
	// RebaseVerification is the checks the rebase pass reported running on exactly this tree, ""
	// when there is none for it.
	RebaseVerification string
	// AfterRework says this round's review already failed once and its findings were reworked, so
	// this is the same round reviewed again.
	AfterRework bool
}

// RebaseSpec names the rebase a fork's merge asked for: the fork's branch, the parent branch and its
// exact commit to rebase onto, and the project's gate command, "" for none. Changed says the merge
// would have landed another change rather than conflicting. CheckOnly runs a pass that only checks
// a rebase that is already finished, such as one made by hand, and changes nothing. Report, when
// set, receives the checks the pass's agent reported running, one per line, once it succeeds.
type RebaseSpec struct {
	Branch       string
	Onto         string
	ParentBranch string
	Gate         string
	Changed      bool
	CheckOnly    bool
	CheckHead    string                                      // exact commit pinned by the host for a check-only pass
	StartHead    string                                      // original branch tip for a private conflict resolution
	Publish      func(context.Context, string, string) error // private checkout, resolved head
	Report       func(checks string)
}
