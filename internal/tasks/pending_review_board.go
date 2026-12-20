package tasks

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/ui"
)

// PendingReview is a task whose final review is still recorded on the host, as coop tasks and
// coop tasks watch --json show it.
type PendingReview struct {
	Queue string             `json:"queue"` // the queue's root, as the caller named it
	ID    string             `json:"id"`
	Phase PendingReviewPhase `json:"phase"`
	// Since is when the loop that took the task into its final review started. It is the one time
	// in the record that a later load does not rewrite.
	Since time.Time `json:"since"`
	// Parked says the task sits in 50_blocked/, where no review runs on it until a person answers.
	Parked bool `json:"parked,omitempty"`
	// LoopRunning says a loop is running over the task's checkout right now. Every task a running
	// loop completes has a record until that loop reviews it, so this one is not left over.
	LoopRunning bool `json:"loop_running,omitempty"`

	// resume is the command that continues the loop that left the review, as that loop recorded it:
	// its target and its queues. A bare "coop loop" needs a default agent and reads the default
	// queues, which a review left under --tasks or in a project with no work.agent has neither of.
	resume string
}

// PendingReviews reads the final review recorded for each of items, the tasks of the queue at root.
// It is the read a board can afford: one plain read per task, as a task's owner record already
// costs. It never lists the registry, which holds every lock the host ever took, and unlike
// LoadPendingReviews it walks no history, rewrites no record and waits for no lock, so it does not
// vouch for a record the way a loop's start does. A record that does not read is reported in
// unreadable, because a loop's start stops on it.
func PendingReviews(root string, items []Item) (reviews []PendingReview, unreadable []error) {
	// The queue's half of a record's name and the registry are the same for every task. Resolving
	// them per task, as readPendingReviewRecord does, cost three times as much on a thousand tasks.
	prefix, err := pendingReviewRecordPrefix(root)
	if err != nil {
		return nil, nil // no queue there, which its own read reports
	}
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		return nil, []error{err}
	}
	defer registry.Close()
	// So is the queue's real path, which every task's key is made from.
	_, canonical, rootErr := leaseAuthorityKey(root, "")
	running := map[string]bool{} // by checkout: one probe each, however many tasks its loop left
	for _, item := range items {
		var record PendingReviewRecord
		var pending bool
		key, err := leaseKeyOf(canonical, item.ID), rootErr
		if err == nil {
			record, pending, err = readPendingReviewFile(registry, prefix+key+pendingReviewFileSuffix)
		}
		if err != nil {
			unreadable = append(unreadable, fmt.Errorf("task %s: %w", item.ID, err))
		}
		if pending {
			workspace := record.Plan.Workspace
			if _, probed := running[workspace]; !probed {
				running[workspace] = loopRunning(workspace)
			}
			reviews = append(reviews, PendingReview{
				Queue: root, ID: item.ID, Phase: record.Phase, Since: record.Plan.CreatedAt,
				Parked: item.State == StateBlocked, LoopRunning: running[workspace], resume: record.Plan.Continue,
			})
		}
	}
	slices.SortFunc(reviews, func(a, b PendingReview) int { return strings.Compare(a.ID, b.ID) })
	return reviews, unreadable
}

// loopRunning reports whether a loop holds the run lock of the checkout at dir (HoldLoopRun). Like
// a lease observation it creates nothing and never waits.
func loopRunning(dir string) bool {
	file, err := lockLoopRun(dir, false, syscall.LOCK_SH|syscall.LOCK_NB)
	if err == nil {
		_ = unlockLeaseFile(file)
		return false
	}
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
}

// pendingReviewActions are the listing's footer lines for the final reviews a stopped loop left on
// items. Two kinds of record are not a loop's to finish and are left out: one a running loop will
// review itself, and one whose task is parked in 50_blocked/, where no review runs until a person
// answers ("Answer blocked tasks" already asks for that). A record that does not read gets its own
// line, because a loop's start stops on it and the listing would otherwise hide why.
func pendingReviewActions(root string, items []Item) []string {
	reviews, unreadable := PendingReviews(root, items)
	reviews = slices.DeleteFunc(reviews, func(r PendingReview) bool { return r.LoopRunning || r.Parked })
	var lines []string
	if line := pendingReviewLine(reviews); line != "" {
		lines = append(lines, line)
	}
	if len(unreadable) > 0 {
		lines = append(lines, "See why co:op cannot read the final review of "+ui.Count(len(unreadable), "task")+": coop tasks watch")
	}
	return lines
}

// pendingReviewLine words reviews as one action, the way "Answer blocked tasks" is one: how many
// tasks, how long ago their loop started, what is unusual about them, and the command, which is the
// oldest loop's own with --review-only.
func pendingReviewLine(reviews []PendingReview) string {
	if len(reviews) == 0 {
		return ""
	}
	oldest, resume, oneLoop, reopened := reviews[0].Since, reviews[0].resume, true, 0
	for _, r := range reviews {
		oneLoop = oneLoop && r.Since.Equal(reviews[0].Since)
		if r.Since.Before(oldest) {
			oldest, resume = r.Since, r.resume
		}
		if r.Phase == PendingReviewReopened {
			reopened++
		}
	}
	line := "Finish the final review of " + ui.Count(len(reviews), "task")
	if !oneLoop {
		line += ", the oldest"
	}
	line += " from a loop started " + ui.Ago(oldest)
	if reopened > 0 {
		line += fmt.Sprintf(" (%d sent back for more work)", reopened)
	}
	return line + ": " + reviewOnlyCommand(resume)
}
