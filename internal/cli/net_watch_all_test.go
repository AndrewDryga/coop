package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/networkview"
)

// Acceptance: one stream follows every project's runs, including a run recorded after the watch
// began. Each line is the run's inspection with its run id and project; an open connection's byte
// counts arrive as they grow, not only at close; a run that finished before the watch began, and a
// poll that changed nothing, print nothing; a run's last line is its final record.
func TestWatchAllProjectsStreamsEveryRunWithItsProject(t *testing.T) {
	const alpha, beta, done = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "cccccccccccccccccccccccccccccccc"
	open := func(id string, sent uint64) networkstate.Inspection {
		connection := netTestConnection("c-"+id, "example.com", "104.20.23.154:443", sent, sent)
		connection.State, connection.Reason = "open", ""
		return networkstate.Inspection{Freshness: networkstate.FreshnessFresh, Revision: networkview.Count(sent),
			Observed: networkview.Snapshot{Sequence: networkview.Count(sent), Connections: []networkview.Connection{connection}}}
	}
	sealed := networkstate.Inspection{Freshness: networkstate.FreshnessTerminal, Revision: 99,
		Observed: networkview.Snapshot{Sequence: 99, Terminal: true}, Receipt: &networkview.Receipt{ID: alpha, Finality: "final", Completeness: "complete"}}
	// What each run's evidence holds at each poll: beta is recorded at the second poll.
	reads := map[string][]networkstate.Inspection{
		alpha: {open(alpha, 10), open(alpha, 20), open(alpha, 20), sealed},
		beta:  {{}, open(beta, 5), open(beta, 5), open(beta, 5)},
	}
	projects := map[string]networkstate.ExecutionSummary{
		alpha: {ID: alpha, Project: "/work/alpha"},
		beta:  {ID: beta, Project: "/work/beta"},
		done:  {ID: done, Project: "/work/gamma", Final: true},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tick := make(chan time.Time, 3)
	for range cap(tick) {
		tick <- time.Unix(0, 0)
	}
	step := -1
	var out bytes.Buffer
	code, err := runNetWatchAll(netWatchAllDeps{
		ctx: ctx, tick: tick, now: time.Now, out: &out,
		ids: func() ([]string, error) {
			step++
			if step == cap(tick) {
				cancel() // the last poll still runs, then the watch stops as Ctrl-C stops it
			}
			if step == 0 {
				return []string{alpha, done}, nil
			}
			return []string{alpha, beta, done}, nil
		},
		run: func(id string) (networkstate.ExecutionSummary, error) {
			if id == done && step != 0 {
				t.Errorf("the watch read a run it already knew")
			}
			return projects[id], nil
		},
		read: func(id string, _ time.Time) (networkstate.Inspection, error) {
			if id == done {
				t.Errorf("the watch read a run that finished before it began")
			}
			return reads[id][step], nil
		},
	})
	if code != 0 || err != nil {
		t.Fatalf("runNetWatchAll = (%d, %v)", code, err)
	}
	type event struct {
		RunID       string `json:"run_id"`
		ProjectName string `json:"project_name"`
		ProjectPath string `json:"project_path"`
		networkstate.Inspection
	}
	var got []string
	for _, line := range strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n") {
		var e event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("a line is not one event: %v\n%s", err, line)
		}
		if e.Freshness == "" || e.ProjectPath == "" || e.ProjectName != strings.TrimPrefix(e.ProjectPath, "/work/") {
			t.Errorf("an event does not carry its own freshness and project: %s", line)
		}
		summary := e.RunID[:1] + "@" + e.ProjectName
		switch {
		case e.Receipt != nil:
			summary += " final"
		case len(e.Observed.Connections) == 1:
			summary += fmt.Sprintf(" sent %d", *e.Observed.Connections[0].SentBytes)
		}
		got = append(got, summary)
	}
	want := []string{"a@alpha sent 10", "a@alpha sent 20", "b@beta sent 5", "a@alpha final"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A run whose summary or evidence cannot be read once is read again on the next tick, not dropped.
func TestWatchAllProjectsRetriesARunItCouldNotRead(t *testing.T) {
	const id = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tick := make(chan time.Time, 3)
	for range cap(tick) {
		tick <- time.Unix(0, 0)
	}
	step := -1
	var out bytes.Buffer
	code, err := runNetWatchAll(netWatchAllDeps{
		ctx: ctx, tick: tick, now: time.Now, out: &out,
		ids: func() ([]string, error) {
			step++
			if step == cap(tick) {
				cancel()
			}
			return []string{id}, nil
		},
		run: func(string) (networkstate.ExecutionSummary, error) {
			if step == 0 {
				return networkstate.ExecutionSummary{}, errors.New("mid-write")
			}
			return networkstate.ExecutionSummary{ID: id, Project: "/work/alpha"}, nil
		},
		read: func(string, time.Time) (networkstate.Inspection, error) {
			if step == 1 {
				return networkstate.Inspection{}, errors.New("mid-write")
			}
			return networkstate.Inspection{Freshness: networkstate.FreshnessFresh, Revision: 1}, nil
		},
	})
	if code != 0 || err != nil {
		t.Fatalf("runNetWatchAll = (%d, %v)", code, err)
	}
	if !strings.Contains(out.String(), `"run_id":"`+id+`"`) {
		t.Fatalf("the run was dropped after a failed read; stream:\n%s", out.String())
	}
}

// The stream is JSON only, and it follows every run, so it takes no run.
func TestWatchAllProjectsRefusesTextAndARun(t *testing.T) {
	a := &app{}
	for args, want := range map[string]string{
		"--all-projects":                 `needs "--json"`,
		"--all-projects --json e644f07a": `Unexpected argument "e644f07a"`,
		"--all-projects --json --follow": `--follow`,
		"e644f07a --all-projects --json": `Unexpected argument "e644f07a"`,
	} {
		code, err := a.cmdNet(append([]string{"watch"}, strings.Fields(args)...))
		if code != 2 || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("coop net watch %s = (%d, %v), want a usage error naming %s", args, code, err, want)
		}
	}
}
