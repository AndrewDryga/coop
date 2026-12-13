// Command coop-network-history reads the local operator's retained denials for
// the desktop. Running net inspect per row would rescan the entire history
// for each run. This reader never starts a runtime or recovers a run.
package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/networkstate"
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
	Destination string    `json:"destination_id,omitempty"`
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
}

type history struct {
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
		r.Through = s.AsOf
		r.Partial = s.Loss.Unknown || s.Loss.DetailTruncated || s.Loss.Records != 0 || s.Coverage.GuardDenials.Status != "exact"
		for _, d := range s.Denials {
			a := attempt{At: d.At, Kind: d.Kind, Reason: d.Reason, Name: d.Name, Peer: d.Peer, Destination: d.DestinationID}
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
	if len(r.Denials) > 0 || r.Partial {
		if r.Denials == nil {
			r.Denials = []attempt{}
		}
		h.Runs = append(h.Runs, r)
	}
}

func read() (history, error) {
	h := history{Runs: []run{}}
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
		skipped, err := e.VisitExecutions(func(record networkstate.Execution) {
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

func main() {
	h, err := read()
	if err != nil || json.NewEncoder(os.Stdout).Encode(h) != nil {
		os.Exit(1)
	}
}
