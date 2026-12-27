package forkctl

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// AutoMerge lasts for one foreground loop. Never reconstruct consent from
// a saved command, an existing fork, or a successful process exit.
type AutoMerge struct {
	control   *Control
	parent    string
	checks    []gateCheck
	selected  map[string]tasks.TaskInstance
	Candidate tasks.ForkCandidate
}

func (c *Control) PlanAutoMerge(repo string, queues, ids []string) (*AutoMerge, error) {
	if err := autoClean(repo); err != nil {
		return nil, err
	}
	ref, err := mergeParentRef(repo)
	if err != nil {
		return nil, err
	}
	if ref == "HEAD" {
		return nil, errors.New("automatic merge needs a checked-out branch")
	}
	checks, err := c.gateFor(repo)
	if err != nil {
		return nil, err
	}
	if len(checks) == 0 {
		return nil, errors.New("set project checks before using automatic merge")
	}
	a := &AutoMerge{control: c, parent: ref, checks: checks, selected: make(map[string]tasks.TaskInstance)}
	for _, id := range ids {
		for _, queue := range queues {
			item, ok, err := tasks.CurrentTask(queue, id)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			if _, seen := a.selected[id]; seen || item.State != tasks.StateTodo {
				return nil, fmt.Errorf("select a unique Todo task for %q", id)
			}
			instance, err := tasks.SelectForkTask(queue, item)
			if err != nil {
				return nil, err
			}
			a.selected[id] = instance
		}
	}
	if len(ids) == 0 || len(a.selected) != len(ids) {
		return nil, errors.New("selected tasks changed")
	}
	return a, nil
}

func (a *AutoMerge) Selected() map[string]tasks.TaskInstance {
	if a == nil {
		return nil
	}
	return a.selected
}

func autoClean(repo string) error {
	status, err := forkspace.GitOutput(repo, "status", "--porcelain", "--untracked-files=no")
	if err != nil || status != "" {
		return errors.Join(errors.New("commit or set aside project changes before automatic merge"), err)
	}
	return nil
}

func (a *AutoMerge) Land(repo string, identity forkspace.Identity) error {
	candidate := a.Candidate
	if candidate.ID == "" || candidate.Fork != identity || len(candidate.Assignments) != len(a.selected) {
		return errors.New("the whole group did not finish review, leaving the fork for you")
	}
	for _, assignment := range candidate.Assignments {
		task := assignment.Index.Task
		want, ok := a.selected[task.Ref.ID]
		if !ok || want.Ref != task.Ref || !want.Generation.SameInstanceAs(task.Generation) {
			return errors.New("reviewed tasks differ from the original selection")
		}
		delete(a.selected, task.Ref.ID)
	}
	// Groups execute in parallel, but each checked rebase needs the previous
	// group's final parent. Ordinary merges still have their normal ref checks.
	unlock, err := forkspace.LockState(repo, ".auto-merge")
	if err != nil {
		return err
	}
	defer unlock()
	if err := checkParentOperation(repo, a.parent, false); err != nil {
		return err
	}
	if err := autoClean(repo); err != nil {
		return err
	}
	plan, err := a.control.mergeGate(repo)
	if err != nil {
		return err
	}
	if plan.image == "" || !reflect.DeepEqual(plan.checks, a.checks) {
		return errors.New("project checks changed during the fork loop")
	}
	plan.parentRef, plan.expected = a.parent, &candidate
	outcome, err := a.control.mergeOne(repo, plan, identity.Name, false)
	defer outcome.approval.close()
	if err != nil {
		return err
	}
	if !outcome.landed {
		return errors.New("fork did not land")
	}
	return nil
}

// Called under the fork lifecycle lock before fetching or recovering a land journal.
func checkAutoCandidate(repo, name string, expected *tasks.ForkCandidate) error {
	identity, ok, err := forkspace.ReadGeneration(repo, name)
	if err != nil || !ok || identity != expected.Fork {
		return errors.Join(errors.New("fork changed since review"), err)
	}
	if _, pending, err := readLandIntent(repo, identity); err != nil || pending {
		return errors.Join(errors.New("cannot resume a previous merge automatically"), err)
	}
	if _, pending, err := tasks.ReadForkCandidateRebase(repo, identity); err != nil || pending {
		return errors.Join(errors.New("the fork needs a rebase before automatic merge"), err)
	}
	current, ok, err := tasks.ReadForkCandidate(repo, identity)
	if err != nil || !ok || !reflect.DeepEqual(current, *expected) {
		return errors.Join(errors.New("reviewed candidate changed"), err)
	}
	return nil
}
