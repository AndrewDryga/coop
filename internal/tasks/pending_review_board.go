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

	workspace string // the checkout whose loop settles the review
}

// PendingReviews reads the final review recorded for each of items, the tasks of the queue at root.
// It is the read a board can afford: one plain read per task, as a task's owner record already
// costs. It never lists the registry, which holds every lock the host ever took, and unlike
// LoadPendingReviews it walks no history, rewrites no record and takes no lock, so it does not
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
	for _, item := range items {
		var record PendingReviewRecord
		var pending bool
		key, err := LeaseAuthorityKey(root, item.ID)
		if err == nil {
			record, pending, err = readPendingReviewFile(registry, prefix+key+pendingReviewFileSuffix)
		}
		if err != nil {
			unreadable = append(unreadable, fmt.Errorf("task %s: %w", item.ID, err))
		}
		if pending {
			reviews = append(reviews, PendingReview{
				Queue: root, ID: item.ID, Phase: record.Phase, Since: record.Plan.CreatedAt,
				Parked: item.State == StateBlocked, workspace: record.Plan.Workspace,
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

// pendingReviewAction is the listing's footer line for the final reviews a stopped loop left on
// items, or "". Every task a running loop completes has such a record until that loop's own review
// settles it, so the tasks of a checkout a loop is running over are left out. A record that does
// not read is left to coop tasks watch, which lists it as a problem.
func pendingReviewAction(root string, items []Item) string {
	reviews, _ := PendingReviews(root, items)
	return pendingReviewLine(slices.DeleteFunc(reviews, func(r PendingReview) bool { return loopRunning(r.workspace) }))
}

// pendingReviewLine words reviews as one action, the way "Answer blocked tasks" is one: how many
// tasks, how long ago their loop started, what is unusual about them, and the command.
func pendingReviewLine(reviews []PendingReview) string {
	if len(reviews) == 0 {
		return ""
	}
	oldest, oneLoop, reopened, parked := reviews[0].Since, true, 0, 0
	for _, r := range reviews {
		oneLoop = oneLoop && r.Since.Equal(reviews[0].Since)
		if r.Since.Before(oldest) {
			oldest = r.Since
		}
		switch {
		case r.Parked:
			parked++
		case r.Phase == PendingReviewReopened:
			reopened++
		}
	}
	line := "Finish the final review of " + ui.Count(len(reviews), "task")
	if !oneLoop {
		line += ", the oldest"
	}
	line += " from a loop started " + ui.Ago(oldest)
	var notes []string
	if reopened > 0 {
		notes = append(notes, fmt.Sprintf("%d sent back for more work", reopened))
	}
	if parked > 0 {
		notes = append(notes, fmt.Sprintf("%d blocked", parked))
	}
	if len(notes) > 0 {
		line += " (" + strings.Join(notes, ", ") + ")"
	}
	return line + ": coop loop --review-only"
}
