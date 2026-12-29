package cli

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/ui"
)

const netWatchAllUsage = "coop net watch --all-projects --json"

// cmdNetWatchAll is `coop net watch --all-projects --json`: one stream of every project's network
// runs, for a program that would otherwise start one watch per run and poll for new ones.
func (a *app) cmdNetWatchAll(args []string) (int, error) {
	const command = "coop net watch"
	asJSON := false
	for _, arg := range args {
		switch {
		case arg == "--all-projects":
		case arg == "--json":
			asJSON = true
		case strings.HasPrefix(arg, "-"):
			return 2, ui.UnknownOptionAmong(arg, command, []string{"--all-projects", "--json"})
		default:
			return 2, ui.UnexpectedArgument(arg, command, netWatchAllUsage)
		}
	}
	if !asJSON {
		return 2, ui.OptionNeedsAnother("--all-projects", "--json", command)
	}
	// Cancellation is a context, not a state change: Ctrl-C stops reading and leaves every run and
	// its evidence as they were.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, gone := untilReaderGone(ctx)
	defer gone()
	ticker := time.NewTicker(netWatchPoll)
	defer ticker.Stop()
	// A host with no filtered run yet has no evidence folder. The watch waits for the first run to
	// create it rather than creating it, as every coop net read leaves it uncreated.
	var evidence *networkstate.Evidence
	defer func() {
		if evidence != nil {
			_ = evidence.Close()
		}
	}()
	// run and read are asked only about ids that ids listed, so the evidence is open by then.
	return runNetWatchAll(netWatchAllDeps{
		ctx: ctx, tick: ticker.C, now: time.Now, out: os.Stdout,
		ids: func() ([]string, error) {
			if evidence == nil {
				opened, err := openNetEvidence()
				if errors.Is(err, fs.ErrNotExist) {
					return nil, nil
				}
				if err != nil {
					return nil, err
				}
				evidence = opened
			}
			return evidence.ExecutionIDs()
		},
		run: func(id string) (networkstate.ExecutionSummary, error) {
			record, err := evidence.Execution(id)
			if err != nil {
				return networkstate.ExecutionSummary{}, err
			}
			return networkstate.ExecutionSummary{ID: record.ID, Project: record.Project, Final: record.Receipt != nil}, nil
		},
		read: func(id string, now time.Time) (networkstate.Inspection, error) {
			return evidence.Inspect(id, now, true)
		},
	})
}

// netWatchAllDeps are the stream's seams, as netWatchDeps are one run's: ids lists the recorded runs
// without reading them, run reads one run's project and whether it has finished, and read inspects
// one run.
type netWatchAllDeps struct {
	ctx  context.Context
	tick <-chan time.Time
	now  func() time.Time
	out  io.Writer
	ids  func() ([]string, error)
	run  func(id string) (networkstate.ExecutionSummary, error)
	read func(id string, now time.Time) (networkstate.Inspection, error)
}

// netWatchEventJSON is one line of the stream: the run's inspection, as `coop net watch <run> --json`
// prints it, with the run and its project named.
type netWatchEventJSON struct {
	RunID       string `json:"run_id"`
	ProjectName string `json:"project_name"`
	ProjectPath string `json:"project_path"`
	networkstate.Inspection
}

type netWatchedRun struct {
	project  string
	previous *networkstate.Inspection
}

// runNetWatchAll follows every unfinished run, and each run recorded after it starts, until Ctrl-C or
// until its reader goes away. Like one run's watch it prints a run when its evidence changed, so an
// open connection's byte counts arrive as often as its gateway records them, and it prints a run's
// last line when its final record exists, then stops reading that run. A run whose record cannot be
// read is read again on the next tick.
func runNetWatchAll(d netWatchAllDeps) (int, error) {
	known := map[string]bool{}
	watched := map[string]*netWatchedRun{}
	discover := func(first bool) error {
		ids, err := d.ids()
		if err != nil {
			return err
		}
		listed := make(map[string]bool, len(ids))
		for _, id := range ids {
			listed[id] = true
			if known[id] {
				continue
			}
			summary, err := d.run(id)
			if err != nil {
				continue // read again on the next tick: the record may be mid-write
			}
			known[id] = true
			// A run that finished before the watch began has nothing more to show. One recorded since
			// is shown even if it already finished between two polls.
			if first && summary.Final {
				continue
			}
			watched[id] = &netWatchedRun{project: summary.Project}
		}
		maps.DeleteFunc(known, func(id string, _ bool) bool { return !listed[id] })
		maps.DeleteFunc(watched, func(id string, _ *netWatchedRun) bool { return !listed[id] })
		return nil
	}
	poll := func() error {
		now := d.now()
		for _, id := range slices.Sorted(maps.Keys(watched)) {
			run := watched[id]
			current, err := d.read(id, now)
			if err != nil {
				continue // read again on the next tick; a run whose record is gone leaves at discovery
			}
			final := current.Receipt != nil
			if run.previous == nil || netEvidenceChanged(*run.previous, current) || final {
				if err := netWriteJSON(d.out, netWatchEventJSON{RunID: id, ProjectName: filepath.Base(run.project),
					ProjectPath: run.project, Inspection: current}); err != nil {
					return err
				}
			}
			run.previous = &current
			if final {
				delete(watched, id)
			}
		}
		return nil
	}
	if err := discover(true); err != nil {
		return 1, err
	}
	if err := poll(); err != nil {
		return netWatchFailure(err)
	}
	for {
		select {
		case <-d.ctx.Done():
			return 0, nil
		case <-d.tick:
			if err := discover(false); err != nil {
				return 1, err
			}
			if err := poll(); err != nil {
				return netWatchFailure(err)
			}
		}
	}
}
