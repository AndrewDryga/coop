// Package forkctl is the fork control plane: everything a fork needs AFTER it exists —
// supervision (claim, stop, reap, detach, logs), listing and status, the review dossier and gate,
// and the fast-forward-only land.
//
// Opening a fork stays in internal/cli beside the other launch paths (`coop fork <name>` resolves a
// preset, a one-off target, an image, and peers, then runs a box exactly as `coop run` and `coop
// acp` do). That is the seam: cli owns LAUNCH, forkctl owns LIFECYCLE. A fork's on-disk contract —
// where it lives, its branch, its lifecycle state file — is internal/forkspace's, one level below.
package forkctl

import (
	"context"
	"io"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// Host is what the fork commands need from the CLI that owns the process and cannot own
// itself: the lazily-detected container runtime (internal/cli caches one per process, so forkctl
// must ask rather than detect its own), and the loop's usage accounting.
//
// Every field is optional and a zero Host is usable — a test that drives a pure-local verb gets a
// harmless no-op default, the same contract tasks.Host and sessionsvc.Host document.
type Host struct {
	// EnsureRuntime detects (and process-wide caches) the container runtime, returning the
	// detected one — the fork verbs that tear a box down need it, the pure-local ones never ask.
	EnsureRuntime func() (runtime.Runtime, error)

	// ForkCost reports a workspace's total loop spend and its human summary, from the loop's own
	// usage telemetry (internal/cli/telemetry.go). Both come from one read, because every caller
	// that wants one is a display site that already has the workspace. An error says why the cost
	// was not counted.
	ForkCost func(ws string) (usd float64, summary string, err error)

	// SettleFilteredRuns settles the filtered runs an earlier, killed coop left behind, on the
	// runtime a filtered gate is about to use. A gate's gateway is a launch like any other, so it
	// asks first, exactly as internal/cli's runBox does; nil settles nothing.
	SettleFilteredRuns func(rt runtime.Runtime)

	// EnsureBaseImage builds Coop's own base when an upgrade named a new tag that a gate about to
	// run needs, as a launch does. Output is the review's log for controller jobs; nil builds nothing.
	EnsureBaseImage func(output io.Writer) error
}

func (h Host) ensureRuntime() (runtime.Runtime, error) {
	if h.EnsureRuntime == nil {
		return runtime.Runtime{}, nil
	}
	return h.EnsureRuntime()
}

func (h Host) ensureBaseImage(output io.Writer) error {
	if h.EnsureBaseImage == nil {
		return nil
	}
	return h.EnsureBaseImage(output)
}

func (h Host) settleFilteredRuns(rt runtime.Runtime) {
	if h.SettleFilteredRuns != nil {
		h.SettleFilteredRuns(rt)
	}
}

func (h Host) forkCost(ws string) (float64, string, error) {
	if h.ForkCost == nil {
		return 0, "", nil
	}
	return h.ForkCost(ws)
}

// costLine is a review or merge header's cost: the summary, or why the cost was not counted.
func (h Host) costLine(ws string) string {
	_, summary, err := h.forkCost(ws)
	if err != nil {
		return err.Error()
	}
	return summary
}

// Control is the fork control plane bound to one command's config and container runtime.
// internal/cli builds one per invocation and dispatches the whole verb family on it, so a step that
// detects the runtime (a stop's reap) and a later step that reads it (the teardown's DownServices)
// see the same runtime — the app-field lifetime this replaced.
type Control struct {
	cfg  *config.Config
	rt   runtime.Runtime
	host Host

	// gateOK is the merge-gate test seam for a whole run of the checks, which then reports and
	// records no check of its own: nil runs the real checks.
	gateOK func(gateRepo, treeDir, img string) bool
	// checkExit is the test seam for one check's box: it returns the check's exit status, writing
	// what the check prints to output when that is set. nil runs the check in the box.
	checkExit func(treeDir string, check gateCheck, output io.Writer) (int, error)
	// settleRuns is the test seam for what a stop settles after the fork's coop is gone: nil runs
	// box.RecoverWorkspaceRuns. It returns how many filtered runs it settled whole.
	settleRuns func(ctx context.Context, rt runtime.Runtime, workspace string) (int, error)
	// askDelete is the test seam for rm's delete question: a test answers it as a person at the
	// terminal would. nil asks the terminal, through ui.DestroyGate's own prompt.
	askDelete func(question string) bool
	// afterIsolatedCheckout interrupts tests after the verified checkout is durable.
	afterIsolatedCheckout func() error
	// afterLandFastForward injects a crash-shaped failure after parent Git authority moved but
	// before the land journal advances. Production leaves it nil; replay tests prove exact recovery.
	afterLandFastForward func() error
	// afterLandCandidateRestore injects a crash after a red gate restored the reviewed workspace
	// but before its restoring journal is retired.
	afterLandCandidateRestore func() error
	// blankBeforeRebase is a blank line coop fork merge --yes owes its header, printed with
	// "Rebasing onto" (noteRebasing) so a refusal before any rebase, which brings its own, has one.
	blankBeforeRebase bool
	// gateOutput, when set, receives what the project's checks print, both streams, instead of the
	// terminal, and each check's end is kept: coop fork review --json puts it in the review.
	gateOutput io.Writer
}

// New binds a control plane to the caller's config and its runtime as detected SO FAR — the zero
// runtime.Runtime is the honest "not detected yet", exactly what the teardown paths test for.
func New(cfg *config.Config, rt runtime.Runtime, host Host) *Control {
	return &Control{cfg: cfg, rt: rt, host: host}
}

// ensureRuntime detects the runtime through the host (which owns the per-process cache) and
// remembers what it got, so the teardown steps that read c.rt directly see the same runtime. A
// runtime the caller already handed over is kept as-is — detection is lazy, and asking twice must
// not replace a working runtime with whatever a second detection (or a zero Host) returns.
func (c *Control) ensureRuntime() error {
	if c.rt.Name != "" {
		return nil
	}
	rt, err := c.host.ensureRuntime()
	if err != nil {
		return err
	}
	c.rt = rt
	return nil
}
