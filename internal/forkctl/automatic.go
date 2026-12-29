package forkctl

import (
	"errors"
	"fmt"
	"maps"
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
	conflict  *autoConflict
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
	if refusal := interruptedCheckoutRefusal(repo); refusal != nil {
		return refusal
	}
	changed, err := forkspace.HasChanges(repo, "--untracked-files=no")
	if err != nil || changed {
		return errors.Join(errors.New("commit or set aside project changes before automatic merge"), err)
	}
	return nil
}

// Only our own aborted merge can grant one pass through the private rebase
// loop. A pending request left by another command is never consent.
type autoConflict struct {
	error
	request tasks.ForkCandidateRebase
}

func (e *autoConflict) Unwrap() error { return e.error }

func (a *AutoMerge) RetryConflict(err error) bool {
	conflict, ok := err.(*autoConflict)
	if !ok || a.conflict != nil {
		return false
	}
	a.conflict = conflict
	return true
}

// CheckResolution runs after the loop has reclaimed its controller. A fresh
// publication must replace the previous candidate before Land can succeed.
func (a *AutoMerge) CheckResolution(repo, ws string, identity forkspace.Identity) error {
	if a == nil || a.conflict == nil {
		return nil
	}
	if err := checkParentOperation(repo, a.parent, false); err != nil {
		return err
	}
	if err := autoClean(repo); err != nil {
		return err
	}
	if err := checkAutoCandidate(repo, identity.Name, &a.Candidate, a.conflict); err != nil {
		return err
	}
	if identity != a.Candidate.Fork || !candidateWorkspaceIntact(ws, identity.Name, a.Candidate) {
		return errors.New("fork changed before automatic conflict resolution")
	}
	a.Candidate = tasks.ForkCandidate{}
	return nil
}

func (a *AutoMerge) Land(repo string, identity forkspace.Identity) error {
	candidate := a.Candidate
	if candidate.ID == "" || candidate.Fork != identity || len(candidate.Assignments) != len(a.selected) {
		return errors.New("the whole group did not finish review, leaving the fork for you")
	}
	selected := maps.Clone(a.selected)
	for _, assignment := range candidate.Assignments {
		task := assignment.Index.Task
		want, ok := selected[task.Ref.ID]
		if !ok || want.Ref != task.Ref || !want.Generation.SameInstanceAs(task.Generation) {
			return errors.New("reviewed tasks differ from the original selection")
		}
		delete(selected, task.Ref.ID)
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

// Called under the fork lifecycle lock or with the loop controller reserved.
func checkAutoCandidate(repo, name string, expected *tasks.ForkCandidate, retry *autoConflict) error {
	identity, ok, err := forkspace.ReadGeneration(repo, name)
	if err != nil || !ok || identity != expected.Fork {
		return errors.Join(errors.New("fork changed since review"), err)
	}
	if _, pending, err := readLandIntent(repo, identity); err != nil || pending {
		return errors.Join(errors.New("cannot resume a previous merge automatically"), err)
	}
	if current, pending, err := tasks.ReadForkCandidateRebase(repo, identity); err != nil || pending != (retry != nil) || pending && current != retry.request {
		return errors.Join(errors.New("fork rebase request changed before automatic merge"), err)
	}
	current, ok, err := tasks.ReadForkCandidate(repo, identity)
	if err != nil || !ok || !reflect.DeepEqual(current, *expected) {
		return errors.Join(errors.New("reviewed candidate changed"), err)
	}
	return nil
}
