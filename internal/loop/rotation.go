package loop

import (
	"fmt"
	"slices"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/ui"
)

// This is the loop's half of a rotation: what it DOES with the active target. Building the
// rotation in the first place — expanding a preset's ladder against the signed-in accounts — is
// credential policy shared with `coop acp` and `coop fork`, so it stays in internal/cli/rotation.go
// and arrives here as Host.BuildRotation or a ready RunSpec.Rotation.

// applyTarget points cfg at the rotation's active target: the agent+account the next iteration
// mounts, and its model (empty clears the tier, so a bare-model target falls through to the
// account's mark / env / agent default). The one choke point for loop start + each rotation.
// Returns the active target's provider — the loop runs THAT agent this iteration (a cross-
// provider ladder swaps it).
func (c *Control) applyTarget(r *ladder.Rotation) string {
	t := r.Active()
	c.cfg.SetActiveProfile(t.Provider, t.Account())
	c.cfg.SetTargetModel(t.Provider, t.Model)
	c.cfg.SetTargetEffort(t.Provider, t.Effort)
	c.cfg.SetTargetFast(t.Provider, t.Fast)
	return t.Provider
}

// RecordedTarget is the target a run of t actually uses, as a task lease records it for coop tasks
// watch: t, with a model or effort it leaves open filled in as cfg resolves it for that provider
// (an explicit one-off choice or a COOP_<AGENT>_MODEL default), so the record names what ran. A
// part nothing at coop's level chose (the agent CLI's own default model) stays empty.
func RecordedTarget(cfg *config.Config, t agents.Target) string {
	if t.Model == "" {
		t.Model = cfg.ModelFor(t.Provider)
	}
	if t.Effort == "" {
		t.Effort = cfg.EffortFor(t.Provider)
	}
	return t.String()
}

// limitCause records whether hint limited target for capacity, and says it in the loop's words.
func (c *Control) limitCause(target agents.Target, hint ladder.LimitHint) string {
	if c.atCapacity == nil {
		c.atCapacity = map[string]bool{}
	}
	c.atCapacity[target.String()] = hint.Capacity
	if hint.Capacity {
		return "is at capacity"
	}
	return "reached its usage limit"
}

// allLimited says why no agent of r can run now, from the last limit limitCause recorded for each,
// and whether capacity alone is the reason.
func (c *Control) allLimited(r *ladder.Rotation) (cause string, atCapacity bool) {
	limited := slices.DeleteFunc(r.Members(), func(target string) bool { return r.LimitedUntil(target).IsZero() })
	full := slices.DeleteFunc(slices.Clone(limited), func(target string) bool { return !c.atCapacity[target] })
	switch len(full) {
	case 0:
		return "All configured agents have reached their usage limits.", false
	case len(limited):
		return "All configured agents are at capacity.", true
	}
	return "Every configured agent is at capacity or has reached its usage limit.", false
}

// rotateOnLimit handles a rate limit with more than one target: advance, point cfg at the
// new active target, and either switch immediately (a free rotation is progress) or, when
// every target is limited, sleep until the soonest reset. Callers re-derive the agent from r.
func (c *Control) rotateOnLimit(r *ladder.Rotation, hint ladder.LimitHint, waits *int, wake <-chan struct{}) {
	prev := r.Active()
	cause := c.limitCause(prev, hint)
	sleep, until := r.OnLimit(hint.ResetAt, *waits, time.Now())
	c.applyTarget(r)
	if sleep > 0 {
		cause, atCapacity := c.allLimited(r)
		ui.Note("%s", cause)
		c.waitOutLimit(sleep, until, atCapacity, wake)
		r.ClearExpired(time.Now())
		return
	}
	printLoopCaution(fmt.Sprintf("%s %s, continuing with %s",
		cleanDiagnosticLine(agents.DisplayTarget(prev.String())), cause,
		cleanDiagnosticLine(agents.DisplayTarget(r.Active().String()))))
	*waits = 0 // only consecutive all-limited waits count toward the stop cap
}

// waitOutLimit is sleepForLimit while the run's note tells coop tasks watch that the task it let go
// of waits for its provider, why and until when.
func (c *Control) waitOutLimit(wait time.Duration, resetAt time.Time, atCapacity bool, wake <-chan struct{}) {
	defer c.loopNote.WaitingForLimit(time.Now().Add(wait), atCapacity)()
	sleepForLimit(wait, resetAt, wake)
}

func printLoopCaution(message string) {
	lines := ui.WrapLines(cleanDiagnosticLine(message), loopOutputWidth(nil)-4)
	ui.Caution("%s", lines[0])
	for _, line := range lines[1:] {
		ui.Note("    %s", line)
	}
}
