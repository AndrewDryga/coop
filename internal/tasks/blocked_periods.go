package tasks

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A task waits for a person while its folder sits in 50_blocked/. MoveTaskDir notes the time of each
// move in and out in the task's log.md, so how long the task waited outlives the answer. Every path
// that blocks or unblocks a task moves its folder through MoveTaskDir, so none can forget the note.

const (
	blockedAtNote   = "Blocked at "   // "Blocked at <RFC 3339 time> on question <n>"
	unblockedAtNote = "Unblocked at " // "Unblocked at <RFC 3339 time>"
	onQuestion      = " on question "
)

// BlockedPeriod is one stretch a task spent in 50_blocked/ waiting for a person, read from the notes
// in its log.md. Question is the decision.md question it waited on first, counting from 1. Until is
// zero while the task still waits.
type BlockedPeriod struct {
	Question int       `json:"question"`
	Since    time.Time `json:"since"`
	Until    time.Time `json:"until,omitzero"`
}

// blockedEvent is one note: a move into blocked (blocked, with its question) or out of it.
type blockedEvent struct {
	at       time.Time
	blocked  bool
	question int
}

// parseBlockedNote reads one log.md note, without its "- ", as a move into or out of blocked. Only
// the exact shapes noteBlockedMove writes count, so a line an agent wrote in its own words is never
// read as one.
func parseBlockedNote(note string) (blockedEvent, bool) {
	if rest, ok := strings.CutPrefix(note, unblockedAtNote); ok {
		at, err := time.Parse(time.RFC3339, rest)
		return blockedEvent{at: at}, err == nil
	}
	rest, ok := strings.CutPrefix(note, blockedAtNote)
	if !ok {
		return blockedEvent{}, false
	}
	when, number, ok := strings.Cut(rest, onQuestion)
	at, err := time.Parse(time.RFC3339, when)
	question, numberErr := strconv.Atoi(number)
	if !ok || err != nil || numberErr != nil || question < 1 || strconv.Itoa(question) != number {
		return blockedEvent{}, false
	}
	return blockedEvent{at: at, blocked: true, question: question}, true
}

// blockedPeriods pairs the move notes in a log.md body into periods, in time order: a fork's copy of
// the log comes back with the project's own notes after its lines. A move in while a period is open
// starts nothing, as when the project accepts a block its fork's copy already noted, and a move out
// with none open ends nothing. The last period is open when no move out followed it.
func blockedPeriods(log string) []BlockedPeriod {
	var events []blockedEvent
	for _, line := range strings.Split(log, "\n") {
		if note, ok := strings.CutPrefix(line, "- "); ok {
			if event, ok := parseBlockedNote(note); ok {
				events = append(events, event)
			}
		}
	}
	slices.SortStableFunc(events, func(a, b blockedEvent) int { return a.at.Compare(b.at) })
	var periods []BlockedPeriod
	open := false
	for _, event := range events {
		switch {
		case event.blocked && !open:
			periods = append(periods, BlockedPeriod{Question: event.question, Since: event.at.UTC()})
			open = true
		case !event.blocked && open:
			periods[len(periods)-1].Until = event.at.UTC()
			open = false
		}
	}
	return periods
}

// stillBlocked reports whether the last of periods has not ended.
func stillBlocked(periods []BlockedPeriod) bool {
	return len(periods) > 0 && periods[len(periods)-1].Until.IsZero()
}

// noteBlockedMove notes in the log.md of the task folder dir that it moved into 50_blocked/ (blocked)
// or out of it, at the clock's time. The move into blocked names the first open question of
// decision.md, or 1 when none is open: each block writes its question after the move, and a new
// round of questions starts at 1. A move in while a period is open and a move out with none open
// write nothing, so a rollback that restored log.md leaves no stray note, and a task blocked before
// Coop kept these notes gets no end it never had a start for. Best-effort, like Coop's other notes:
// the move holds whether or not the note is written.
func noteBlockedMove(dir string, blocked bool) {
	root, err := OpenTaskMetadataRoot(dir)
	if err != nil {
		return
	}
	defer root.Close()
	log, _, err := readOptionalTaskMetadataFile(root, "log.md")
	if err != nil || stillBlocked(blockedPeriods(string(log))) == blocked {
		return
	}
	at := clock().UTC().Format(time.RFC3339)
	if !blocked {
		_ = appendTaskLogNoteIn(root, unblockedAtNote+at)
		return
	}
	question := 1
	if body, _, err := readOptionalTaskMetadataFile(root, "decision.md"); err == nil {
		if i := slices.IndexFunc(parseDecisions(string(body)), func(s decisionSection) bool { return !s.Answered }); i >= 0 {
			question = i + 1
		}
	}
	_ = appendTaskLogNoteIn(root, fmt.Sprintf("%s%s%s%d", blockedAtNote, at, onQuestion, question))
}

// A status watcher revisits every archived task even when only one open
// task changed. Keep parsed periods, never the body of the log.
type periodCache struct {
	stamp       os.FileInfo
	hasDecision bool
	states      []StatePeriod
	blocks      []BlockedPeriod
}

var archivedPeriods sync.Map // log path → periodCache

// Read the log once for both histories. An open block that disagrees
// with the folder lost its end note and is omitted.
func taskPeriods(item Item) ([]StatePeriod, []BlockedPeriod) {
	path := filepath.Join(item.Dir, "log.md")
	return taskPeriodsFrom(item, func() (os.FileInfo, error) { return os.Lstat(path) }, func() ([]byte, error) {
		log, _, err := readOptionalTaskMetadataPath(path)
		return log, err
	})
}

// taskPeriodsIn is taskPeriods through the task's open folder, for a read that has it open.
func taskPeriodsIn(opened *os.Root, item Item) ([]StatePeriod, []BlockedPeriod) {
	return taskPeriodsFrom(item, func() (os.FileInfo, error) { return opened.Lstat("log.md") }, func() ([]byte, error) {
		log, _, err := readOptionalTaskMetadataFile(opened, "log.md")
		return log, err
	})
}

func taskPeriodsFrom(item Item, lstat func() (os.FileInfo, error), read func() ([]byte, error)) ([]StatePeriod, []BlockedPeriod) {
	path := filepath.Join(item.Dir, "log.md")
	var stamp os.FileInfo
	if item.State == StateDone {
		stamp, _ = lstat()
		if stamp == nil || validateTaskMetadataFile("log.md", stamp) != nil {
			return nil, nil
		}
		if hit, ok := archivedPeriods.Load(path); ok {
			old := hit.(periodCache)
			if old.hasDecision == item.HasDecision && os.SameFile(stamp, old.stamp) && stamp.ModTime().Equal(old.stamp.ModTime()) && stamp.Size() == old.stamp.Size() {
				return slices.Clone(old.states), slices.Clone(old.blocks)
			}
		}
	}
	log, err := read()
	if err != nil {
		return nil, nil
	}
	body := string(log)
	states := statePeriods(body, item.State)
	var periods []BlockedPeriod
	if item.HasDecision {
		periods = blockedPeriods(body)
		if stillBlocked(periods) && item.State != StateBlocked {
			periods = periods[:len(periods)-1]
		}
	}
	if stamp != nil {
		archivedPeriods.Store(path, periodCache{stamp, item.HasDecision, slices.Clone(states), slices.Clone(periods)})
	}
	return states, periods
}

// openBlockedSince is when the period item still waits in began, or zero when none is recorded.
func openBlockedSince(periods []BlockedPeriod) time.Time {
	if !stillBlocked(periods) {
		return time.Time{}
	}
	return periods[len(periods)-1].Since
}
