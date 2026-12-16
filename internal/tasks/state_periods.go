package tasks

import (
	"slices"
	"strings"
	"time"
)

// StatePeriod is a recorded stay in a queue state. Only a stay that still
// matches the task folder can have no end. These notes never determine state.
type StatePeriod struct {
	State string    `json:"state"`
	Since time.Time `json:"since"`
	Until time.Time `json:"until,omitzero"`
	Filed bool      `json:"filed,omitempty"`
}

const stateNotePrefix = "Task entered "

func transitionNote(from, to string) string {
	return transitionAt(from, to, clock())
}

func transitionAt(from, to string, at time.Time) string {
	return stateNotePrefix + StateLabel(to) + " from " + StateLabel(from) + " at " + at.UTC().Format(time.RFC3339Nano)
}

type stateMove struct {
	from, to string
	at       time.Time
}

// Match the whole note so a worker's own sentence beginning "Task entered" survives.
func parseStateNote(text string) (stateMove, bool) {
	body, ok := strings.CutPrefix(text, stateNotePrefix)
	if !ok {
		return stateMove{}, false
	}
	valid := func(s string) bool {
		return s == "todo" || s == "in_progress" || s == "blocked" || s == "done" || s == "backlog"
	}
	to, rest, _ := strings.Cut(body, " from ")
	from, when, _ := strings.Cut(rest, " at ")
	at, err := time.Parse(time.RFC3339Nano, when)
	return stateMove{from, to, at.UTC()}, err == nil && valid(to) && (valid(from) || from == "new") && from != to
}

// A fork may return a copy of earlier notes, or the same transition the
// parent recorded later. Pair only adjacent, matching moves. A missing note
// leaves a gap instead of attributing the whole gap to the previous state.
func statePeriods(log, current string) []StatePeriod {
	var moves []stateMove
	for line := range strings.SplitSeq(log, "\n") {
		if body, ok := strings.CutPrefix(line, "- "); ok {
			if m, valid := parseStateNote(body); valid {
				moves = append(moves, m)
			}
		}
	}
	slices.SortStableFunc(moves, func(a, b stateMove) int { return a.at.Compare(b.at) })
	var out []StatePeriod
	var last stateMove
	for _, m := range moves {
		if m == last {
			continue
		}
		if last.to == m.from && last.to != "backlog" {
			out = append(out, StatePeriod{State: last.to, Since: last.at, Until: m.at, Filed: last.from == "new"})
		}
		last = m
	}
	if last.to != "" && last.to == StateLabel(current) && last.to != "backlog" {
		out = append(out, StatePeriod{State: last.to, Since: last.at, Filed: last.from == "new"})
	}
	return out
}
