package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/networkview"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"github.com/AndrewDryga/coop/internal/testutil/teststate"
)

func TestMain(m *testing.M) { os.Exit(teststate.Isolate(m.Run)) }

func TestLocalHistory(t *testing.T) {
	at := time.Date(2026, 12, 12, 18, 0, 5, 0, time.UTC)
	record := networkstate.Execution{ID: "one", LaunchAgent: "codex", StartedAt: at.Add(-time.Minute), Endpoint: "private-endpoint"}
	record.Snapshot.Denials = []networkview.Denial{{At: at, Kind: "dns_denied", Name: "docs.example"}}
	record.Snapshot.Coverage.GuardDenials.Status = "exact"
	log := sshagent.RunLogFile{Run: "one", Started: at, Lines: []sshagent.LogLine{{Allowed: true, Host: "allowed.example"}, {At: at.Format(time.RFC3339), Host: "git.example", Key: "private-key"}}}
	var h history
	h.add(record, log)
	if len(h.Runs) != 1 || h.Runs[0].Agent != "codex" || len(h.Runs[0].Denials) != 2 || h.Partial != 0 {
		t.Fatalf("combined run: %+v", h)
	}
	for _, d := range h.Runs[0].Denials {
		if d.At != at {
			t.Fatalf("wrong event time: %v", d.At)
		}
	}
	log.Lost = 3
	h.add(networkstate.Execution{}, log)
	if h.Partial != 1 || !h.Runs[1].Started.IsZero() || h.Runs[1].Agent != "" || len(h.Runs[1].Denials) != 1 {
		t.Fatalf("SSH-only run: %+v", h)
	}
	h.add(networkstate.Execution{ID: "setup", Purpose: "qualification"}, sshagent.RunLogFile{})
	if len(h.Runs) != 3 || !h.Runs[2].Setup || !h.Runs[2].Partial || h.Runs[2].Denials == nil {
		t.Fatalf("lost coverage on a run without events: %+v", h)
	}
	out, err := json.Marshal(h)
	if err != nil || strings.Contains(string(out), "private-") || strings.Contains(string(out), "allowed.example") {
		t.Errorf("unexpected projection: %s (%v)", out, err)
	}
}
