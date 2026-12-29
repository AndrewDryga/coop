package cli

import (
	"context"
	"errors"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
)

// orphanSweepTimeout bounds the sweep. It is housekeeping on the way into real work — if the
// runtime is slow or wedged, giving up costs an orphan that the next run (or `coop doctor`) still
// sees, while blocking would cost the command the user actually asked for.
const orphanSweepTimeout = 10 * time.Second

// sweepOrphanBoxes removes the boxes of THIS repo whose supervising host process is provably dead —
// a coop killed by SIGKILL (or a reboot mid-run) never fires `--rm`, and nothing else watches the
// box, so an orphan keeps a provider session burning tokens with no host-side observer. Cleanup is
// pull-only, so it rides the entry points that already reap: loop start, fork start, and `coop
// build`'s recycle. An editor session or direct launch sweeps less, see sweepBeforeFirstBox.
//
// Failure is silent by design. This is not the command the user ran: a broken runtime is about to
// be reported loudly by that command's own box work, and a runtime with no label inspection at all
// (Apple's container) must not print a line on every single start. `coop doctor` is where the state
// of the sweep is reported on demand.
func (a *app) sweepOrphanBoxes(repo string) {
	result := a.collectOrphanBoxes(repo)
	noteRemovedOrphans(result)
	if result.RemovedNetworks > 0 {
		ui.Note("Removed %s", ui.Count(result.RemovedNetworks, "unused co:op network"))
	}
	noteSettledFilteredRuns(result.RecoveredFilteredRuns)
}

// sweepBeforeFirstBox removes what killed runs left in repo, before an editor session or a direct
// `coop <agent>` or `coop run` starts its first box. A person who works there may run no loop, fork or
// build in a project for days, and a killed session's services run until something removes them. It finishes before the box starts
// because a dead stack can break that box's own services: one with a writable bind into the
// repository gets them refused, and one holding a fixed host port makes them fail to start.
//
// Every launch waits for these two listings. runBox retires filesystem helpers and settles filtered
// runs unless the desktop supervisor already did the latter alongside this sweep. Session sweeps take
// dead task channels. The pass over every project's unused networks stays with the commands that have
// time for it; a killed session's own network goes with its services.
func (a *app) sweepBeforeFirstBox(repo string) {
	if a.ensureRuntime() != nil {
		return
	}
	noteRemovedOrphans(a.reapRepoOrphans(repo))
}

// noteRemovedOrphans is the lines a command prints for the containers a sweep removed.
func noteRemovedOrphans(result loop.Preparation) {
	if result.RemovedBoxes > 0 {
		ui.Note("Removed %s whose co:op processes had stopped", ui.Count(result.RemovedBoxes, "box", "boxes"))
	}
	if result.RemovedServices > 0 {
		ui.Note("Removed %s whose co:op processes had stopped", ui.Count(result.RemovedServices, "project service container"))
	}
}

// noteSettledFilteredRuns is the line a launch prints for what settleInterruptedFilteredRuns settled.
func noteSettledFilteredRuns(settled int) {
	if settled > 0 {
		ui.Detail("recovered %s whose coop process is gone (coop net runs --all-projects)", ui.Count(settled, "interrupted filtered run"))
	}
}

func (a *app) collectOrphanBoxes(repo string) loop.Preparation {
	var result loop.Preparation
	if repo == "" || a.sweptRepos[repo] {
		return result // one sweep per repo per process
	}
	if a.sweptRepos == nil {
		a.sweptRepos = map[string]bool{}
	}
	a.sweptRepos[repo] = true
	if err := a.ensureRuntime(); err != nil {
		return result
	}
	// A loop launches its boxes inside its engine, past runBox, so its start carries the daily
	// temp sweep; fork starts and a build's recycle start it here too.
	a.startTempReap()
	result = a.reapRepoOrphans(repo)
	// A dead run's task channel is an empty volume: housekeeping nobody needs to hear about.
	sweepStep(func(ctx context.Context) (int, error) { return box.ReapOrphanChannels(ctx, a.rt, repo) })
	sweepStep(func(ctx context.Context) (int, error) { return box.RecoverFilesystemAdmissions(ctx, a.rt, repo) })
	// Networks are not scoped to a repo — a coop project's leftover network from ANY workspace
	// eats one of Docker's ~31 subnets — so one pass per process covers them all.
	if a.sweptNetworks {
		return result
	}
	a.sweptNetworks = true
	result.RemovedNetworks = sweepStep(func(ctx context.Context) (int, error) { return box.ReapOrphanNetworks(ctx, a.rt) })
	result.RecoveredFilteredRuns = a.settleInterruptedFilteredRuns()
	return result
}

// reapRepoOrphans removes the boxes and services killed runs left in repo, each only on proof that its
// supervisor is gone. The services go second: a dead box still holds their network.
func (a *app) reapRepoOrphans(repo string) loop.Preparation {
	var listing *box.CoopListing // one listing answers for both
	boxes := sweepStep(func(ctx context.Context) (removed int, err error) {
		removed, listing, err = box.ReapOrphanBoxes(ctx, a.rt, repo)
		return removed, err
	})
	services := sweepStep(func(ctx context.Context) (int, error) {
		return box.ReapListedOrphanServices(ctx, a.rt, repo, listing)
	})
	return loop.Preparation{RemovedBoxes: boxes, RemovedServices: services}
}

// sweepStep runs one step of a sweep under its own budget, so a pile of leftovers in one cannot
// starve the next.
func sweepStep(reap func(context.Context) (int, error)) int {
	ctx, cancel := context.WithTimeout(context.Background(), orphanSweepTimeout)
	defer cancel()
	n, _ := reap(ctx)
	return n
}

// runBox is box.Run for a host launch that may be filtered. A filtered one first settles what earlier
// killed runs left behind — before its own gateway exists, so it can never touch it — and notes what
// it settled unless the launch runs quiet. The loop settles once at its start, through the sweep.
// A launch through here also starts the daily temp sweep when it is due: the box keeps the process
// alive long enough for it to finish.
func (a *app) runBox(spec box.RunSpec) (int, error) {
	return a.launchBox(spec, nil)
}

func (a *app) launchBox(spec box.RunSpec, checkout *sessionRun) (int, error) {
	release, err := a.desktopLaunch(&spec)
	if err != nil {
		return 1, err
	}
	defer release()
	a.startTempReap()
	ctx, cancel := context.WithTimeout(context.Background(), orphanSweepTimeout)
	_, _ = box.RecoverFilesystemAdmissions(ctx, a.rt, spec.Repo)
	cancel()
	if spec.CapturedEgress != nil {
		if settled := a.settleInterruptedFilteredRuns(); !spec.Quiet {
			noteSettledFilteredRuns(settled)
		}
	}
	if spec.CommandStarted.IsZero() {
		spec.CommandStarted = a.started
	}
	if a.editorLease != nil {
		return a.runEditorChild(spec)
	}
	if checkout != nil {
		code, err := a.runSessionCheckout(spec, checkout)
		if checkout.published && spec.ForkName == "" {
			ctx, cancel := context.WithTimeout(context.Background(), savedSessionLimit)
			defer cancel()
			a.retrySavedSessions(ctx, spec.Repo, func(key string) bool { return key == checkout.kept })
		}
		return code, err
	}
	return box.Run(a.cfg, a.rt, spec)
}

// recoverNetworkRuns is box.RecoverNetworkRuns; a variable so tests can see which launches settle.
var recoverNetworkRuns = box.RecoverNetworkRuns

// settleInterruptedFilteredRuns finishes the cleanup of filtered runs whose coop died before its own
// teardown did — a SIGKILL, a crash, a supervisor's escalation. Their gateway containers and volumes
// carry coop.network.* labels, so the box sweep never sees them; recovery removes exactly what each
// run recorded, and only once its supervisor is provably gone. Loop, fork and build reach it through
// the sweep; a direct, editor or session launch through runBox and a fork's gate through forkctl's
// SettleFilteredRuns, and only when filtered: finding the pending runs reads every retained run
// record (0.1s at five hundred), which a filtered launch's gateway dwarfs and an open or offline
// launch must not pay. The same pass removes finished records past networkstate.ExecutionRetention,
// which keeps that read bounded, and the policy snapshots nothing uses any more. A launch admits
// before it settles, and admitting marks its snapshot in use, so the pass never removes the one the
// launch is about to load. Once per process; it returns how many runs it settled.
func (a *app) settleInterruptedFilteredRuns() int {
	if a.settledNetworkRuns {
		return 0
	}
	a.settledNetworkRuns = true
	return settleNetworkRuns(a.rt)
}

// settleNetworkRuns is one bounded recovery pass over every pending run, counting the runs it
// settled whole. A failure is silent: the run stays pending and the next filtered launch asks again.
func settleNetworkRuns(rt runtime.Runtime) int {
	ctx, cancel := context.WithTimeout(context.Background(), orphanSweepTimeout)
	defer cancel()
	results, err := recoverNetworkRuns(ctx, rt, "")
	var unreadable *box.UnreadableNetworkRuns
	if err != nil && !errors.As(err, &unreadable) {
		return 0
	}
	settled := 0
	for _, result := range results {
		if result.Skipped == "" && len(result.Pending) == 0 && len(result.Failures) == 0 {
			settled++
		}
	}
	return settled
}
