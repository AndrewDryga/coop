package tasks

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/AndrewDryga/coop/internal/ui"
)

// `coop tasks resume <id>`: a person ends a task's wait for the host (needs_host), so a box can work
// the task again. It is a host command only: a box has no coop, and its task tools cannot clear the
// marker (MarkTaskNeedsHost refuses a blank reason).

const resumeUsage = "coop tasks resume <task-id> [--json]"

// HostResumeRefusal is why ResumeHostTask changed nothing: the task does not wait for the host, or
// somebody holds it.
type HostResumeRefusal struct {
	ID     string
	Holder string // who holds the task; empty when it has no needs_host line to remove
}

func (e *HostResumeRefusal) Error() string {
	if e.Holder == "" {
		return fmt.Sprintf("task %s has no needs_host line", e.ID)
	}
	return fmt.Sprintf("task %s is held: %s", e.ID, e.Holder)
}

// ResumeHostTask removes the needs_host line from t's task.md in the queue at root and, when a fork
// holds the task, from the copy that fork's agent reads, and returns each task.md it changed. Every
// other line of both files stays as it was (setTaskNeedsHostRoot). It holds the task's lease and
// owner locks from the first check to the last write, so no box takes the task halfway. A task a box
// leases, and one a live process other than actor claimed, is refused with nothing changed: that
// holder is still working from the text it read. A fork's copy is checked the way the fork's own
// resume checks it before either file is written, and written through its opened folder.
// authorityRepo is the project the queue's forks belong to.
func ResumeHostTask(authorityRepo, root string, t Item, actor ClaimActor) (changed []string, err error) {
	ownerLock, unlock, err := lockLeaseThenOwner(root, t.ID)
	if err != nil {
		if errors.Is(err, ErrTaskLeased) {
			return nil, &HostResumeRefusal{ID: t.ID, Holder: "leased by another controller: " + observeLeaseAt(root, t.ID, time.Now()).label()}
		}
		return nil, err
	}
	defer func() { err = unlock(err) }()
	current, ok, err := CurrentTask(root, t.ID)
	if err != nil {
		return nil, err
	}
	if !ok || current.State != t.State || current.Dir != t.Dir {
		return nil, fmt.Errorf("task %s moved before it could be resumed", t.ID)
	}
	record, owned, _, err := ownerLock.readClaim()
	if err != nil {
		return nil, err
	}
	if owned && competingClaim(record, actor) {
		return nil, &HostResumeRefusal{ID: t.ID, Holder: TaskOwnerLabel(record)}
	}
	var copyRoot *os.Root
	copyFile := ""
	if owned && record.Kind == TaskOwnerFork && record.Fork != nil {
		projection, err := openAssignedProjection(authorityRepo, *record.Fork)
		if err != nil {
			return nil, fmt.Errorf("open fork %s's copy of task %s: %w", record.Fork.Fork.Name, t.ID, err)
		}
		defer projection.Close()
		projected, err := validateForkProjectionOpened(root, t.ID, *record.Fork, projection)
		if err != nil {
			return nil, fmt.Errorf("check fork %s's copy of task %s: %w", record.Fork.Fork.Name, t.ID, err)
		}
		if projected.Item.NeedsHost != "" {
			if copyRoot, err = openProjectedTask(projection, projected.State, t.ID); err != nil {
				return nil, err
			}
			defer copyRoot.Close()
			copyFile = filepath.Join(projected.Item.Dir, "task.md")
		}
	}
	if current.NeedsHost == "" && copyRoot == nil {
		return nil, &HostResumeRefusal{ID: t.ID}
	}
	// The project's file first: a stop between the two leaves what a person's hand edit of that file
	// alone leaves, which the fork's resume and a second run of this command both finish.
	if current.NeedsHost != "" {
		if err := setTaskNeedsHost(current.Dir, ""); err != nil {
			return nil, err
		}
		changed = append(changed, filepath.Join(current.Dir, "task.md"))
	}
	if copyRoot != nil {
		if err := setTaskNeedsHostRoot(copyRoot, ""); err != nil {
			return changed, fmt.Errorf("remove needs_host from the fork's copy %s: %w", copyFile, err)
		}
		changed = append(changed, copyFile)
	}
	return changed, nil
}

func tasksFolderResume(project, root string, args []string) (int, error) {
	asJSON := false
	id := ""
	for _, arg := range args { // validateArgs already refused other options and a second ID
		if arg == "--json" {
			asJSON = true
		} else {
			id = arg
		}
	}
	if id == "" {
		return 2, ui.MissingArgument("task ID", "coop tasks resume", resumeUsage)
	}
	t, err := FindTask(root, id)
	if err != nil {
		return lookupExit(err), err
	}
	safe := ui.SafeInline(t.ID)
	if t.State != StateTodo && t.State != StateInProgress {
		return 1, ui.CommandFailed("Could not resume "+safe, "It is "+StateLabel(t.State)+". Only a todo or in-progress task waits for the host.")
	}
	actor := captureClaimActor(realClaimActorProbe, os.Getppid(), ui.IsTerminal(os.Stdin), ClaimActor{})
	changed, err := ResumeHostTask(project, root, t, actor)
	var refused *HostResumeRefusal
	switch {
	case errors.As(err, &refused) && refused.Holder == "":
		return 1, ui.CommandFailed("Could not resume "+safe, "Its task.md has no needs_host line.",
			[2]string{"Task file:", filepath.Join(t.Dir, "task.md")})
	case errors.As(err, &refused):
		return 1, ui.CommandFailed("Could not resume "+safe, "It is "+ui.SafeInline(refused.Holder)+". Nothing changed.",
			[2]string{"Task file:", filepath.Join(t.Dir, "task.md")})
	case err != nil && len(changed) > 0:
		return -1, fmt.Errorf("%w — changed %s; run it again: coop tasks resume %s", err, changed[0], t.ID)
	case err != nil:
		return -1, err
	}
	if asJSON {
		body, err := json.MarshalIndent(struct {
			Version int      `json:"version"`
			ID      string   `json:"id"`
			State   string   `json:"state"`
			Changed []string `json:"changed"`
		}{1, t.ID, StateLabel(t.State), changed}, "", "  ")
		if err != nil {
			return -1, err
		}
		_, err = fmt.Fprintln(os.Stdout, string(body))
		return 0, err
	}
	ui.OK("Resumed task: %s", t.Title)
	ui.Note("")
	for _, file := range changed {
		ui.Note("  Removed needs_host: %s", file)
	}
	return 0, nil
}
