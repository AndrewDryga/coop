package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/ui"
)

const (
	stopSyntax = "coop stop <id> [--kill] [--json]"
	// stopShortID is how much of a box's ID a row shows; stopMinPrefix is the shortest prefix
	// accepted, so a slip of one or two characters never picks a box.
	stopShortID   = 8
	stopMinPrefix = 4
)

// stopGrace bounds how long coop stop waits after SIGTERM: a box with filtered networking removes
// its gateway, volumes and receipt before it exits. stopKillWait is the wait after SIGKILL, and
// stopContainerTimeout bounds the removal of the containers a killed box left. Variables so a test
// can shorten them.
var (
	stopGrace            = 15 * time.Second
	stopKillWait         = 5 * time.Second
	stopContainerTimeout = 30 * time.Second
)

// stopOwnPIDs is this process and its ancestors: coop stop never signals one of them, or a
// command run from inside a session would end the session it runs in.
var stopOwnPIDs = func() []int {
	pids := []int{os.Getpid()}
	for pid := os.Getppid(); pid > 1 && len(pids) < 64; pid = processidentity.Parent(pid) {
		pids = append(pids, pid)
	}
	return pids
}

// stopResult is coop stop --json's one object.
type stopResult struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Role string `json:"role"`
	PID  int    `json:"pid"`
	// Result is stopped (it exited after SIGTERM), killed (it was sent SIGKILL) or already_gone
	// (its process had ended before, and only what it left was removed).
	Result            string `json:"result"`
	ContainersRemoved int    `json:"containers_removed"`
}

// cmdStop stops one running box of this project, named by its coop status --json runs[].id: the
// coop process that supervises it gets SIGTERM, then SIGKILL if it does not exit (--kill: SIGKILL
// at once). A killed process cannot remove its containers or its record, so stop does.
func (a *app) cmdStop(args []string) (int, error) {
	kill, asJSON, ref := false, false, ""
	options := []string{"--kill", "--json"}
	for _, arg := range args {
		switch {
		case arg == "--kill":
			kill = true
		case arg == "--json":
			asJSON = true
		case strings.HasPrefix(arg, "-"):
			return 2, unknownOptionErr(arg, "coop stop", options)
		case ref != "":
			return 2, ui.UnexpectedArgument(arg, "coop stop", stopSyntax)
		default:
			ref = arg
		}
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	observations, problems := forkspace.Executions(repo)
	observation, err := stopResolve(observations, problems, ref)
	if err != nil {
		return 2, err
	}
	result, err := a.stopBox(repo, observation, kill)
	if err != nil {
		return 1, err
	}
	if asJSON {
		body, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			return 1, err
		}
		fmt.Println(string(body))
	}
	return 0, nil
}

// stopResolve finds the one box ref names: its full ID, or a prefix only one box has. Every other
// answer is a refusal that lists boxes as rows, and none is a guess. A registry with unreadable
// records is not a complete list, so there only a full ID is accepted.
func stopResolve(observations []forkspace.ExecutionObservation, problems []error, ref string) (forkspace.ExecutionObservation, error) {
	rows := [][2]string{{"Usage:", stopSyntax}, {"Help:", ui.HelpCommand("coop stop")}}
	var running, matches []forkspace.ExecutionObservation
	for _, observation := range observations {
		if observation.Record.ID == ref {
			return observation, nil
		}
		if observation.Running {
			running = append(running, observation)
		}
		if len(ref) >= stopMinPrefix && strings.HasPrefix(observation.Record.ID, ref) {
			matches = append(matches, observation)
		}
	}
	switch {
	case ref == "":
		refusal := ui.MissingArgument("box ID", "coop stop", stopSyntax)
		refusal.Choices = stopRows(running, observations)
		return forkspace.ExecutionObservation{}, refusal
	case len(problems) > 0:
		return forkspace.ExecutionObservation{}, &ui.UsageError{
			Headline: fmt.Sprintf("Could not select a box for %q", ref),
			Cause:    "Some activity records could not be read: " + errors.Join(problems...).Error() + "\nUse a full box ID.",
			Rows:     rows,
		}
	case len(matches) == 1:
		return matches[0], nil
	case len(matches) > 1:
		return forkspace.ExecutionObservation{}, &ui.UsageError{
			Headline: fmt.Sprintf("Box ID %q matches %d boxes", ref, len(matches)),
			Choices:  stopRows(matches, observations), Rows: rows,
		}
	}
	return forkspace.ExecutionObservation{}, &ui.UsageError{
		Headline: fmt.Sprintf("No box matches %q", ref),
		Choices:  stopRows(running, observations), Rows: rows,
	}
}

// stopRows is one row per box: the shortest prefix of its ID, eight characters or more, that no
// other box of the project shares, then its kind and role.
func stopRows(boxes, all []forkspace.ExecutionObservation) []string {
	rows := make([]string, 0, len(boxes))
	for _, observation := range boxes {
		id := observation.Record.ID
		short := id
		for n := stopShortID; n < len(id); n++ {
			if !slices.ContainsFunc(all, func(other forkspace.ExecutionObservation) bool {
				return other.Record.ID != id && strings.HasPrefix(other.Record.ID, id[:n])
			}) {
				short = id[:n]
				break
			}
		}
		rows = append(rows, fmt.Sprintf("%s  %s  %s", short, observation.Record.Kind, observation.Record.Role))
	}
	return rows
}

// stopBox ends the process observation names, then removes the containers and the record that
// process could not. It signals only a process whose identity the kernel confirms, and ends a
// record only once no container of the box is left, as every other cleanup of a dead box does.
func (a *app) stopBox(repo string, observation forkspace.ExecutionObservation, kill bool) (stopResult, error) {
	record := observation.Record
	pid, token := record.PID, record.Token
	short := record.ID[:min(stopShortID, len(record.ID))]
	name := fmt.Sprintf("box %s (%s %s, pid %d)", short, record.Kind, record.Role, pid)
	result := stopResult{ID: record.ID, Kind: string(record.Kind), Role: string(record.Role), PID: pid, Result: "already_gone"}
	unverified := func() error {
		return fmt.Errorf("%s could not be checked, so it was not signalled — inspect it with: ps -p %d -o pid=,lstart=,command=; if it is gone, remove its record: %s",
			name, pid, "rm -- "+shellWord(observation.Path()))
	}
	switch {
	case observation.Foreign:
		return result, fmt.Errorf("%s was started on %s, so Coop cannot signal it from here — stop it there with: coop stop %s; if that system is gone, remove its record: %s",
			name, forkspace.ProcTokenSystem(token), short, "rm -- "+shellWord(observation.Path()))
	case observation.Stale:
	case !observation.Running:
		return result, unverified()
	case slices.Contains(stopOwnPIDs(), pid):
		return result, fmt.Errorf("%s runs this command, so it was not signalled — stop it from another terminal", name)
	default:
		signal := func(sig syscall.Signal) error {
			switch identity := forkspace.ProcessIdentityOf(pid, token); {
			case forkspace.OwnerProvablyDead(identity):
				return nil
			case identity != forkspace.ProcessIdentityMatch:
				return unverified()
			}
			// A box started in the background leads its own process group: signal the group, or
			// the pid alone when it leads none.
			if forkspace.SignalPID(-pid, sig) != nil {
				_ = forkspace.SignalPID(pid, sig)
			}
			return nil
		}
		gone := false
		if !kill {
			ui.Note("Stopping %s", name)
			if err := signal(syscall.SIGTERM); err != nil {
				return result, err
			}
			gone = waitForLoopExit(pid, token, stopGrace)
			result.Result = "stopped"
		}
		if !gone {
			ui.Note("Killing %s", name)
			if err := signal(syscall.SIGKILL); err != nil {
				return result, err
			}
			if !waitForLoopExit(pid, token, stopKillWait) {
				return result, fmt.Errorf("%s did not exit after SIGKILL — retry: coop stop --kill %s", name, short)
			}
			result.Result = "killed"
		}
	}
	if err := a.ensureRuntime(); err != nil {
		return result, fmt.Errorf("the process of box %s is gone, but its containers could not be checked — retry: coop stop %s: %w", short, short, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), stopContainerTimeout)
	removed, err := a.rt.RemoveByLabel(ctx, box.LabelExecution, record.ID)
	cancel()
	result.ContainersRemoved = removed
	if err != nil {
		return result, fmt.Errorf("the process of box %s is gone, but its containers could not be removed — retry: coop stop %s: %w", short, short, err)
	}
	if err := forkspace.EndExecution(repo, record); err != nil {
		return result, fmt.Errorf("the process of box %s is gone, but its record could not be removed: %w", short, err)
	}
	switch result.Result {
	case "stopped":
		ui.OK("Stopped box %s", short)
	case "killed":
		ui.OK("Killed box %s", short)
	default:
		ui.OK("Removed the record of box %s: its process (pid %d) was already gone", short, pid)
	}
	if removed > 0 {
		ui.Note("Containers removed: %d", removed)
	}
	return result, nil
}
