package forkspace

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"syscall"
)

// ExecutionFacts says who works in a running box: its agent and the target it runs, the roles
// its preset gave it, and, for a loop's box, whether it does the work or reviews it. It is for a
// person or a tool to read (coop status). No decision reads it.
//
// It lives in a folder of its own beside the execution registry, keyed by the execution's ID,
// because the registry reads its records strictly: a Coop of another build reading a field it does
// not know would refuse the whole registry and with it every fork change.
type ExecutionFacts struct {
	Version int    `json:"version"`
	ID      string `json:"id"` // the execution record's ID
	Agent   string `json:"agent,omitempty"`
	// Target is agent:model/effort@account as this box runs it.
	Target string               `json:"target,omitempty"`
	Stage  string               `json:"stage,omitempty"` // work or review, for a loop's box
	Roles  []ExecutionFactsRole `json:"roles,omitempty"`
	// Session is the same for every box one editor session (one coop acp process) started, and
	// Label is the name that session was given (coop acp --label). A dev server has only a label.
	Session string `json:"session,omitempty"`
	Label   string `json:"label,omitempty"`
	// The loop run's usage over the stages it finished before this box started, as the stages'
	// result events reported it. Absent until a stage finished, and the cost absent until a stage
	// reported one.
	TokensIn        *int     `json:"tokens_in,omitempty"`
	TokensOut       *int     `json:"tokens_out,omitempty"`
	ReportedCostUSD *float64 `json:"reported_cost_usd,omitempty"`
}

// RunUsage is a loop run's usage so far, as ExecutionFacts carries it.
type RunUsage struct {
	TokensIn, TokensOut int
	ReportedCostUSD     *float64
}

// ExecutionFactsRole is one role the lead can hand work to: its name as the preset writes it, its
// mode (consult, delegate or native) and the target of its first rung.
type ExecutionFactsRole struct {
	Name   string `json:"name"`
	Mode   string `json:"mode"`
	Target string `json:"target,omitempty"`
}

const (
	executionFactsVersion = 1
	executionFactsFolder  = "execution-facts"
	executionFactsLimit   = 16 << 10
)

// WriteExecutionFacts records facts for the running execution facts.ID, and removes the facts of
// executions that no longer have a record, which a process killed before it ended left behind.
func WriteExecutionFacts(repo string, facts ExecutionFacts) error {
	if !validExecutionID(facts.ID) {
		return errors.New("execution facts need the execution's ID")
	}
	facts.Version = executionFactsVersion
	body, err := json.Marshal(facts)
	if err != nil {
		return err
	}
	root, err := OpenStateRoot(repo, executionFactsFolder, true)
	if err != nil {
		return err
	}
	defer root.Close()
	tmp := "." + facts.ID + ".tmp"
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(body)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	if err := root.Rename(tmp, facts.ID+".json"); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	pruneExecutionFacts(repo, root)
	return nil
}

// RemoveExecutionFacts removes the facts of execution id, when it ends.
func RemoveExecutionFacts(repo, id string) {
	if !validExecutionID(id) {
		return
	}
	root, err := OpenStateRoot(repo, executionFactsFolder, false)
	if err != nil {
		return
	}
	defer root.Close()
	_ = root.Remove(id + ".json")
}

// ReadExecutionFacts reads the facts of every execution that has them, by execution ID. A file it
// cannot read or that names another ID is skipped: the facts describe, and nothing waits on them.
func ReadExecutionFacts(repo string) map[string]ExecutionFacts {
	root, err := OpenStateRoot(repo, executionFactsFolder, false)
	if err != nil {
		return nil
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return nil
	}
	entries, _ := dir.ReadDir(executionRecordCount)
	_ = dir.Close()
	out := map[string]ExecutionFacts{}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !validExecutionID(id) || entry.IsDir() {
			continue
		}
		data, err := ReadRecordIn(root, entry.Name(), "execution facts", executionFactsLimit)
		if err != nil {
			continue
		}
		var facts ExecutionFacts
		if json.Unmarshal(data, &facts) != nil || facts.ID != id || facts.Version != executionFactsVersion {
			continue
		}
		out[id] = facts
	}
	return out
}

// pruneExecutionFacts removes facts whose execution has no record any more.
func pruneExecutionFacts(repo string, root *os.Root) {
	observations, problems := Executions(repo)
	if len(problems) > 0 {
		return // an unreadable registry cannot say which facts are stale
	}
	live := map[string]bool{}
	for _, observation := range observations {
		live[observation.Record.ID] = true
	}
	dir, err := root.Open(".")
	if err != nil {
		return
	}
	entries, _ := dir.ReadDir(executionRecordCount)
	_ = dir.Close()
	for _, entry := range entries {
		if id, ok := strings.CutSuffix(entry.Name(), ".json"); ok && validExecutionID(id) && !live[id] {
			_ = root.Remove(entry.Name())
		}
	}
}
