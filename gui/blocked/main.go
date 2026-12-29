// Command coop-network-history reads the local operator's retained denials for
// the desktop. Running net inspect per row would rescan the entire history
// for each run. This reader never starts a runtime or recovers a run.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/sshagent"
)

// Only this projection crosses the private pipe. In particular, never encode
// an Execution, a receipt or the identity fields of an SSH log.
type attempt struct {
	At          time.Time `json:"at,omitzero"`
	Kind        string    `json:"kind"`
	Reason      string    `json:"reason"`
	Name        string    `json:"name,omitempty"`
	Peer        string    `json:"peer,omitempty"`
	Port        int       `json:"port,omitempty"`
	Request     string    `json:"request,omitempty"`
	Destination string    `json:"destination_id,omitempty"`
}

// One allowed connection of a recent run, for the desktop's Connections list after a restart.
type connection struct {
	At         time.Time `json:"at,omitzero"`
	Name       string    `json:"name,omitempty"`
	Peer       string    `json:"peer,omitempty"`
	Transport  string    `json:"transport"`
	Failed     bool      `json:"failed,omitempty"`
	Unexpected bool      `json:"unexpected,omitempty"`
	Bytes      uint64    `json:"bytes,omitempty"`
}

type run struct {
	Setup   bool      `json:"setup,omitempty"`
	ID      string    `json:"id"`
	Project string    `json:"project"`
	Agent   string    `json:"agent,omitempty"`
	Session string    `json:"session,omitempty"`
	Started time.Time `json:"started,omitzero"`
	Through time.Time `json:"through,omitzero"`
	Partial bool      `json:"partial,omitempty"`
	Denials []attempt `json:"denials"`
	// Only a read with --since lists these.
	Live        bool         `json:"live,omitempty"`
	Connections []connection `json:"connections,omitempty"`
}

type history struct {
	// What each reason code in the runs means, in coop's own words.
	Reasons map[string]string `json:"reasons"`
	// With a start, only the runs that were still going then, each with its connections.
	since      time.Time
	Runs       []run `json:"runs"`
	Unreadable int   `json:"unreadable"`
	Partial    int   `json:"partial"`
}

func (h *history) add(record networkstate.Execution, log sshagent.RunLogFile) {
	r := run{ID: record.ID, Project: record.Project, Agent: record.LaunchAgent, Session: record.SessionID, Started: record.StartedAt}
	if record.ID == "" {
		r.ID, r.Project = log.Run, log.Project
	} else {
		r.Setup = record.Purpose == "qualification"
		s := record.Snapshot
		if !h.since.IsZero() {
			if s.AsOf.Before(h.since) && record.StartedAt.Before(h.since) {
				return
			}
			r.Live = runLive(record)
			for _, c := range s.Connections {
				unexpected := c.Reason == "unexpected_agent_connection"
				// A connection with no name is the filter's own traffic, such as its resolver.
				if r.Setup || c.Name == "" && !unexpected {
					continue
				}
				at := c.ObservedAt
				if c.StartedAt != nil {
					at = *c.StartedAt
				}
				row := connection{At: at, Name: c.Name, Peer: c.Peer, Transport: c.Transport, Unexpected: unexpected, Failed: c.State == "failed"}
				if c.SentBytes != nil {
					row.Bytes += uint64(*c.SentBytes)
				}
				if c.ReceivedBytes != nil {
					row.Bytes += uint64(*c.ReceivedBytes)
				}
				r.Connections = append(r.Connections, row)
			}
		}
		r.Through = s.AsOf
		r.Partial = s.Loss.Unknown || s.Loss.DetailTruncated || s.Loss.Records != 0 || s.Coverage.GuardDenials.Status != "exact"
		for _, d := range s.Denials {
			a := attempt{At: d.At, Kind: d.Kind, Reason: d.Reason, Name: d.Name, Peer: d.Peer, Destination: d.DestinationID}
			if !d.Withheld && d.Name != "" && d.Kind == "admission_failed" {
				a.Request = d.Request
			}
			if d.Port != nil {
				a.Port = *d.Port
			}
			r.Denials = append(r.Denials, a)
		}
	}
	r.Partial = r.Partial || log.Lost > 0 || log.Unreadable > 0
	for _, line := range log.Lines {
		if line.Allowed {
			continue
		}
		at, _ := time.Parse(time.RFC3339Nano, line.At)
		r.Denials = append(r.Denials, attempt{At: at, Kind: "ssh_denied", Reason: line.Reason, Name: line.Host, Port: line.Port})
	}
	if r.Partial {
		h.Partial++
	}
	if len(r.Denials) > 0 || len(r.Connections) > 0 || r.Partial {
		if r.Denials == nil {
			r.Denials = []attempt{}
		}
		h.Runs = append(h.Runs, r)
	}
}

// clockSlack is how far a record's own times may be ahead of its file's: the filter takes them from
// its container's clock, and a Mac's virtual machine can drift from the Mac.
const clockSlack = time.Hour

func read(since time.Time) (history, error) {
	h := history{Runs: []run{}, Reasons: map[string]string{}, since: since}
	dir, err := box.SSHRunLogDir()
	if err != nil {
		return h, err
	}
	logs, unreadable, err := sshagent.RunLogs(dir)
	if err != nil {
		return h, err
	}
	h.Unreadable = unreadable
	ssh := make(map[string]sshagent.RunLogFile, len(logs))
	for _, l := range logs {
		ssh[l.Run] = l
	}
	root, err := box.NetworkStatePath()
	if err != nil {
		return h, err
	}
	e, err := networkstate.OpenEvidence(root, nil)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return h, err
	}
	if err == nil {
		defer e.Close()
		var skip func(string, time.Time) bool
		if !since.IsZero() {
			skip = func(id string, written time.Time) bool {
				// A run with an SSH log is read, so its log never lists as a run of its own.
				_, logged := ssh[id]
				return !logged && written.Before(since.Add(-clockSlack))
			}
		}
		skipped, err := e.VisitExecutions(skip, func(record networkstate.Execution) {
			h.add(record, ssh[record.ID])
			delete(ssh, record.ID)
		})
		if err != nil {
			return h, err
		}
		h.Unreadable += skipped
	}
	for _, l := range ssh {
		h.add(networkstate.Execution{}, l)
	}
	for _, r := range h.Runs {
		for _, d := range r.Denials {
			if _, ok := h.Reasons[d.Reason]; !ok && networkstate.KnownReason(d.Reason) {
				h.Reasons[d.Reason] = networkstate.DiagnosticReason(d.Reason)
			}
		}
	}
	// Older records lack the launch agent. The loop also records its exact
	// network run ID, including in a fork's own checkout.
	agents := map[string]map[string]string{}
	for i := range h.Runs {
		r := &h.Runs[i]
		if len(r.Denials) == 0 || r.Agent != "" || r.Setup || r.Project == "" {
			continue
		}
		if agents[r.Project] == nil {
			agents[r.Project] = loop.NetworkAgents(r.Project)
		}
		r.Agent = agents[r.Project][r.ID]
	}
	return h, nil
}

// Keep a stopped runtime's path so the desktop can start it. Only send
// fixed reasons to the UI, never configuration values or command errors.
type runtimeSelection struct {
	Path  string `json:"path"`
	Issue string `json:"issue,omitempty"`
}

func desktopRuntime() runtimeSelection {
	cfg, err := config.Load()
	if err != nil {
		return runtimeSelection{Issue: "configuration"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rt, err := runtime.DetectContext(ctx, cfg.RuntimeName)
	if err != nil {
		switch cfg.RuntimeName {
		case "container", "docker":
			if _, lookup := exec.LookPath(cfg.RuntimeName); lookup != nil {
				return runtimeSelection{Issue: "missing_" + cfg.RuntimeName}
			}
		case "":
			return runtimeSelection{Issue: "missing"}
		}
		return runtimeSelection{Issue: "configuration"}
	}
	path, err := exec.LookPath(rt.Name)
	if err != nil {
		return runtimeSelection{Issue: "missing"}
	}
	choice := runtimeSelection{Path: path}
	if rt.IsApple() && !rt.AppleReady() {
		// DetectContext already checked Apple's service and version.
		if rt.EnsureDaemonContext(ctx) != nil {
			choice.Issue = "stopped"
		} else {
			choice.Issue = "unsupported"
		}
	}
	return choice
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--runtime" {
		if json.NewEncoder(os.Stdout).Encode(desktopRuntime()) != nil {
			os.Exit(1)
		}
		return
	}
	var since time.Time
	if len(os.Args) == 3 && os.Args[1] == "--since" {
		at, err := strconv.ParseInt(os.Args[2], 10, 64)
		if err != nil || at <= 0 {
			os.Exit(2)
		}
		since = time.Unix(at, 0)
	}
	h, err := read(since)
	if err != nil || json.NewEncoder(os.Stdout).Encode(h) != nil {
		os.Exit(1)
	}
}

// supervisorRunning is box.NetworkSupervisorRunning, replaced in tests.
var supervisorRunning = box.NetworkSupervisorRunning

// runLive reports whether a run still runs, as coop net runs decides it: it has no final receipt,
// its last snapshot was not its last, and the process that supervises it is alive. A run whose
// supervisor died keeps a snapshot that never became terminal, and would otherwise read as live
// for as long as its record is kept.
func runLive(record networkstate.Execution) bool {
	if record.Snapshot.Terminal || (record.Receipt != nil && record.Receipt.Finality == "final") {
		return false
	}
	return supervisorRunning(record.Supervisor)
}
