package forkspace

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// A worker's log keeps, beside it, where each part of its output begins: one JSON line per part,
// {"log":"<dev>:<inode>","offset":N,"task":"<id>"} where a task attempt's banner begins, and no task
// where anything else does: a run's start, a review, the closing report. N is the log's size at that
// moment, so coop loop logs --task and coop fork logs --task can print one task's attempts without
// reading the output itself, which an agent writes and could make look like a banner.

// AttemptMark is one line of a log's marks.
type AttemptMark struct {
	Log    string `json:"log"` // the log file's device and inode
	Offset int64  `json:"offset"`
	Task   string `json:"task,omitempty"`
}

// AttemptMarksPath is the marks file of the log at logPath: @loop.attempts beside @loop.log, and
// <name>.attempts beside a fork's <name>.log.
func AttemptMarksPath(logPath string) string {
	return strings.TrimSuffix(logPath, ".log") + ".attempts"
}

// AttemptMarker appends the marks of one log while a worker writes it.
type AttemptMarker struct {
	repo, base string   // the marks file, in repo's records folder
	log        *os.File // the log the worker writes, for its size
	identity   string   // the log's device and inode
}

// OpenAttemptMarker returns the marker for the log at logPath, which is in repo's records folder and
// must be the file log is open on: a mark counts only bytes that land in that log. Its first mark
// starts a run, so a run that follows one which stopped mid-attempt is not read as that attempt.
func OpenAttemptMarker(repo, logPath string, log *os.File) (*AttemptMarker, error) {
	if filepath.Dir(logPath) != StateDir(repo) {
		return nil, fmt.Errorf("log %s is not in the project's records folder", logPath)
	}
	open, err := log.Stat()
	if err != nil {
		return nil, err
	}
	named, err := os.Lstat(logPath)
	if err != nil {
		return nil, err
	}
	if !os.SameFile(open, named) {
		return nil, fmt.Errorf("the output is not the log %s", logPath)
	}
	identity := logIdentity(open)
	if identity == "" {
		return nil, fmt.Errorf("could not identify the log %s", logPath)
	}
	m := &AttemptMarker{repo: repo, base: filepath.Base(AttemptMarksPath(logPath)), log: log, identity: identity}
	return m, m.Mark("")
}

// Mark records that the next output begins a part: task's attempt, or another part when task is "".
func (m *AttemptMarker) Mark(task string) error {
	info, err := m.log.Stat()
	if err != nil {
		return err
	}
	line, err := json.Marshal(AttemptMark{Log: m.identity, Offset: info.Size(), Task: task})
	if err != nil {
		return err
	}
	f, err := createStateFile(m.repo, m.base, os.O_WRONLY|os.O_APPEND)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	return errors.Join(err, f.Close())
}

// ReadAttemptMarks reads, in order, the marks of log, the file open at logPath; a log with none has no
// marks file. A line a worker was still writing, or that a stopped worker left unfinished, is skipped,
// and so is a mark of another file, such as a log since made new at the same path.
func ReadAttemptMarks(logPath string, log os.FileInfo) ([]AttemptMark, error) {
	identity := logIdentity(log)
	if identity == "" {
		return nil, fmt.Errorf("could not identify the log %s", logPath)
	}
	f, err := OpenStateFile(AttemptMarksPath(logPath))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var marks []AttemptMark
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			return marks, nil // a last line without its newline is still being written
		}
		if err != nil {
			return nil, err
		}
		var mark AttemptMark
		if json.Unmarshal(line, &mark) != nil || mark.Offset < 0 || mark.Log != identity {
			continue
		}
		marks = append(marks, mark)
	}
}

// logIdentity names the file info describes by its device and inode, or "" when it cannot.
func logIdentity(info os.FileInfo) string {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino)
}
