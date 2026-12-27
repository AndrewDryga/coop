package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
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
	record.Snapshot.Denials = []networkview.Denial{
		{At: at, Kind: "admission_failed", Name: "docs.example", Request: "POST /docs?page"},
		{At: at, Kind: "admission_failed", Withheld: true, Request: "GET /private-path"},
	}
	record.Snapshot.Connections = []networkview.Connection{{Name: "docs.example", State: "failed"}}
	record.Snapshot.Coverage.GuardDenials.Status = "exact"
	log := sshagent.RunLogFile{Run: "one", Started: at, Lines: []sshagent.LogLine{{Allowed: true, Host: "allowed.example"}, {At: at.Format(time.RFC3339), Host: "git.example", Key: "private-key"}}}
	h := history{since: at.Add(-time.Hour)}
	h.add(record, log)
	h.since = time.Time{}
	if len(h.Runs) != 1 || h.Runs[0].Agent != "codex" || len(h.Runs[0].Denials) != 3 || h.Partial != 0 {
		t.Fatalf("combined run: %+v", h)
	}
	if h.Runs[0].Denials[0].Request != "POST /docs?page" || !h.Runs[0].Connections[0].Failed {
		t.Fatal("lost recorded request or upstream failure")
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

func TestDesktopRuntime(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("COOP_CONF", filepath.Join(dir, "coop.conf"))
	t.Setenv("COOP_RUNTIME", "")
	if err := os.WriteFile(os.Getenv("COOP_CONF"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"docker", "container"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string) {
		t.Helper()
		got := desktopRuntime()
		if got.Path != filepath.Join(dir, want) {
			t.Fatalf("selected %+v, want %q", got, want)
		}
	}
	check("docker")
	if err := os.WriteFile(os.Getenv("COOP_CONF"), []byte("COOP_RUNTIME=container\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Unsetenv("COOP_RUNTIME"); err != nil {
		t.Fatal(err)
	}
	check("container")
	t.Setenv("COOP_RUNTIME", "docker")
	check("docker")
	if err := os.Remove(filepath.Join(dir, "docker")); err != nil {
		t.Fatal(err)
	}
	if got := desktopRuntime(); got != (runtimeSelection{Issue: "missing_docker"}) {
		t.Fatalf("explicit Docker selection fell back: %+v", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_RUNTIME", "container")
	apple := filepath.Join(dir, "container")
	if err := os.WriteFile(apple, []byte(`#!/bin/sh
echo '{"status":"stopped"}'
exit 1
`), 0755); err != nil {
		t.Fatal(err)
	}
	if got := desktopRuntime(); runtime.GOOS == "darwin" && got != (runtimeSelection{Path: apple, Issue: "stopped"}) {
		t.Fatalf("lost the action to start Apple Container: %+v", got)
	}
	if err := os.Remove(apple); err != nil {
		t.Fatal(err)
	}
	if got := desktopRuntime(); got != (runtimeSelection{Issue: "missing_container"}) {
		t.Fatalf("explicit Apple selection fell back: %+v", got)
	}
	t.Setenv("COOP_CONF", "relative")
	if got := desktopRuntime(); got != (runtimeSelection{Issue: "configuration"}) {
		t.Fatalf("misreported invalid config: %+v", got)
	}
}

// A run reads as live only while its supervisor runs: 43 records with a snapshot that never
// became terminal read as live on 2026-12-20 while coop net runs listed one.
func TestRunLiveNeedsARunningSupervisor(t *testing.T) {
	old := supervisorRunning
	t.Cleanup(func() { supervisorRunning = old })
	running := true
	supervisorRunning = func(networkstate.Supervisor) bool { return running }
	open := networkstate.Execution{ID: "open"}
	if !runLive(open) {
		t.Error("a run with a running supervisor and no last snapshot is live")
	}
	running = false
	if runLive(open) {
		t.Error("a run whose supervisor is gone is not live")
	}
	running = true
	ended := open
	ended.Snapshot.Terminal = true
	if runLive(ended) {
		t.Error("a run with its last snapshot is not live")
	}
	final := open
	final.Receipt = &networkview.Receipt{Finality: "final"}
	if runLive(final) {
		t.Error("a run with a final receipt is not live")
	}
}
