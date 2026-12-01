package sshagent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	if !validRunID(run) {
		return nil, fmt.Errorf("sshagent: %q is not a run ID", run)
	}
	if err := ownerOnlyDir(dir); err != nil {
		return nil, err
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
		HostKey: ev.HostKey, Count: ev.Count}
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

// maxLogLine bounds one line a reader takes from a run's log. Coop writes lines of a few hundred
// bytes, with every free-text field cut to 64; a longer one is not Coop's.
const maxLogLine = 4 << 10

// RunLogFile is one run's SSH log as the views read it: its decisions in order, how many it did not
// keep, and how many lines could not be read as this run's.
type RunLogFile struct {
	Run, Project, Mode string
	Started            time.Time // the first decision's time; zero for a log with none
	Lines              []LogLine // decisions only: the closing lost line is folded into Lost
	Lost               int       // decisions the log did not keep
	Unreadable         int       // lines that were not a decision of this run
}

// ReadRunLog reads <dir>/<run>.jsonl: at most MaxRunLogLines decisions and the lost line, each line
// at most a few KiB. A line that is not this run's decision is counted, never shown.
func ReadRunLog(dir, run string) (RunLogFile, error) {
	if !validRunID(run) {
		return RunLogFile{}, fmt.Errorf("sshagent: %q is not a run ID", run)
	}
	path := filepath.Join(dir, run+".jsonl")
	info, err := os.Lstat(path)
	if err != nil {
		return RunLogFile{}, err
	}
	if !info.Mode().IsRegular() {
		return RunLogFile{}, fmt.Errorf("sshagent: %s is not a regular file", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return RunLogFile{}, err
	}
	defer file.Close()
	out := RunLogFile{Run: run}
	scanner := bufio.NewScanner(io.LimitReader(file, int64(MaxRunLogLines+1)*maxLogLine))
	scanner.Buffer(make([]byte, 0, 1024), maxLogLine)
	for scanner.Scan() {
		var line LogLine
		decoder := json.NewDecoder(bytes.NewReader(scanner.Bytes()))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&line) != nil || line.V != 1 || line.Run != run || line.Kind == "" ||
			len(out.Lines) >= MaxRunLogLines && line.Kind != KindLost {
			out.Unreadable++
			continue
		}
		if line.Kind == KindLost {
			out.Lost += max(line.Count, 0)
			continue
		}
		if len(out.Lines) == 0 {
			out.Project, out.Mode = line.Project, line.Mode
			out.Started, _ = time.Parse(time.RFC3339, line.At)
		}
		out.Lines = append(out.Lines, line)
	}
	if scanner.Err() != nil {
		out.Unreadable++ // a line too long to be Coop's ends the read; what came before still counts
	}
	return out, nil
}

// RunLogs reads every run's log in dir, in no particular order. A missing dir holds no logs; a file
// that is not a run's log is skipped, and one that cannot be read is counted.
func RunLogs(dir string) ([]RunLogFile, int, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	var logs []RunLogFile
	unreadable := 0
	for _, entry := range entries {
		run, ok := strings.CutSuffix(entry.Name(), ".jsonl")
		if !ok || !validRunID(run) {
			continue
		}
		log, err := ReadRunLog(dir, run)
		if err != nil {
			unreadable++
			continue
		}
		logs = append(logs, log)
	}
	return logs, unreadable, nil
}

// ownerOnlyDir makes dir when missing and checks it is a folder only its owner can use.
func ownerOnlyDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("sshagent: %s is not an owner-only folder", dir)
	}
	return nil
}

func validRunID(id string) bool {
	return len(id) == 32 && strings.Trim(id, "0123456789abcdef") == ""
}
