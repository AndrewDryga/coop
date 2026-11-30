package sshagent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// MaxRunLogLines bounds one run's SSH log. A box that floods its agent with refused requests fills
// it; past the bound each event is only counted, and one "lost" line at close says how many.
const MaxRunLogLines = 4096

// LogLine is one line of a run's SSH log (<run-id>.jsonl): an Event and the run it belongs to.
// It holds no signature, session ID or signed data, because an Event carries none.
type LogLine struct {
	V         int    `json:"v"`
	At        string `json:"at"`
	Run       string `json:"run"`
	Project   string `json:"project,omitempty"`
	Mode      string `json:"mode,omitempty"`
	Conn      int    `json:"conn,omitempty"`
	Kind      string `json:"kind"`
	Allowed   bool   `json:"allowed"`
	Reason    string `json:"reason,omitempty"`
	Cause     string `json:"cause,omitempty"`
	Request   string `json:"request,omitempty"`
	Extension string `json:"extension,omitempty"`
	Host      string `json:"host,omitempty"`
	Port      int    `json:"port,omitempty"`
	User      string `json:"user,omitempty"`
	Key       string `json:"key,omitempty"`
	HostKey   string `json:"host_key,omitempty"`
	Prompt    string `json:"prompt,omitempty"`
	Count     int    `json:"count,omitempty"`
}

// KindLost is the closing line of a log that reached MaxRunLogLines; Count is how many events it
// did not keep.
const KindLost = "lost"

// RunLog is the Recorder a launch gives its proxy: an owner-only JSON-lines file only this run's
// coop writes, one line per decision, at most MaxRunLogLines of them.
type RunLog struct {
	mu                 sync.Mutex
	file               *os.File
	run, project, mode string
	lines, lost        int
	now                func() time.Time
}

// OpenRunLog creates <dir>/<run>.jsonl, and dir itself owner-only when missing. run is a run ID of
// 32 lowercase hex characters; an existing log is never appended to, so two runs never share one.
func OpenRunLog(dir, run, project, mode string) (*RunLog, error) {
	if len(run) != 32 || strings.Trim(run, "0123456789abcdef") != "" {
		return nil, fmt.Errorf("sshagent: %q is not a run ID", run)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("sshagent: %s is not an owner-only folder", dir)
	}
	file, err := os.OpenFile(filepath.Join(dir, run+".jsonl"), os.O_WRONLY|os.O_CREATE|os.O_EXCL|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return &RunLog{file: file, run: run, project: project, mode: mode, now: time.Now}, nil
}

// Record writes one event, or counts it once the log is full or closed. A write that fails is
// counted the same way: the run goes on, and the lost line says something is missing.
func (l *RunLog) Record(ev Event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil || l.lines >= MaxRunLogLines {
		l.lost++
		return
	}
	line := LogLine{Conn: ev.Conn, Kind: ev.Kind, Allowed: ev.Allowed, Reason: ev.Reason, Cause: ev.Cause,
		Request: ev.Request, Extension: ev.Extension, Host: ev.Host, Port: ev.Port, User: ev.User, Key: ev.Key,
		HostKey: ev.HostKey, Prompt: ev.Prompt, Count: ev.Count}
	if err := l.write(line); err != nil {
		l.lost++
		return
	}
	l.lines++
}

func (l *RunLog) write(line LogLine) error {
	line.V, line.At, line.Run, line.Project, line.Mode = 1, l.now().UTC().Format(time.RFC3339), l.run, l.project, l.mode
	data, err := json.Marshal(line)
	if err != nil {
		return err
	}
	_, err = l.file.Write(append(data, '\n'))
	return err
}

// Close ends the log, first with a lost line when events were not kept. Later events are counted
// and dropped; a second Close does nothing.
func (l *RunLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	var err error
	if l.lost > 0 {
		err = l.write(LogLine{Kind: KindLost, Count: l.lost})
	}
	err = errors.Join(err, l.file.Close())
	l.file = nil
	return err
}
