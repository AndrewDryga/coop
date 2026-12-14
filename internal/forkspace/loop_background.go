package forkspace

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// A project's background loop (coop loop -d) keeps its output and the note of how it ended in the
// project's records folder, beside the fork records. The names start with "@", which no fork name
// may, so neither ever reads as a fork's. Its liveness is its execution record (ExecutionLocalLoop,
// ExecutionRoleDetachedWorker), like every other supervised process.
const (
	loopLogName  = "@loop.log"
	loopExitName = "@loop.exit.json"
)

// LoopLogPath is the background loop's log.
func LoopLogPath(repo string) string { return filepath.Join(StateDir(repo), loopLogName) }

// OpenLoopLog opens the background loop's log for a worker's output. Like OpenLog, earlier runs'
// output stays and a new run in a log that holds some begins with a line saying so.
func OpenLoopLog(repo string) (*os.File, error) {
	f, err := createStateFile(repo, loopLogName, os.O_WRONLY|os.O_APPEND)
	if err != nil {
		return nil, err
	}
	if info, err := f.Stat(); err == nil && info.Size() > 0 {
		_, _ = f.WriteString("\n" + loopRunStartPrefix + "started again at " + time.Now().Format("2006-01-02 15:04:05") + " ──\n")
	}
	return f, nil
}

// LoopExit is how the project's last background loop ended, for coop status --json: its exit status
// and, when it failed, the first line of why. Like a fork's loop-error note it is a display hint.
type LoopExit struct {
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
	EndedAt   time.Time `json:"ended_at"`
	ExitCode  int       `json:"exit_code"`
	Error     string    `json:"error,omitempty"`
}

// WriteLoopExit replaces the note of how the background loop ended.
func WriteLoopExit(repo string, exit LoopExit) error {
	data, err := json.Marshal(exit)
	if err != nil {
		return err
	}
	return replaceStateFile(repo, loopExitName, append(data, '\n'))
}

// ReadLoopExit reads the note; ok is false when there is none.
func ReadLoopExit(repo string) (exit LoopExit, ok bool, err error) {
	path := filepath.Join(StateDir(repo), loopExitName)
	data, err := readWorkerRecord(unix.AT_FDCWD, path, path)
	if errors.Is(err, os.ErrNotExist) {
		return LoopExit{}, false, nil
	}
	if err != nil {
		return LoopExit{}, false, err
	}
	if err := json.Unmarshal(data, &exit); err != nil {
		return LoopExit{}, false, err
	}
	return exit, true, nil
}

// RemoveLoopExit removes the note when a new background loop starts; none is no error.
func RemoveLoopExit(repo string) error {
	dir, err := openExistingStateDir(repo)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := unix.Unlinkat(int(dir.Fd()), loopExitName, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return &os.PathError{Op: "remove", Path: filepath.Join(StateDir(repo), loopExitName), Err: err}
	}
	return nil
}

// BackgroundLoops returns the background loop records of the checkout repo: the worker that runs
// now, or one whose process is gone or could not be checked. problems are registry parts that
// could not be read.
func BackgroundLoops(repo string) ([]ExecutionObservation, []error) {
	observations, problems := Executions(repo)
	var loops []ExecutionObservation
	for _, observation := range observations {
		record := observation.Record
		if record.Kind == ExecutionLocalLoop && record.Role == ExecutionRoleDetachedWorker && sameFolder(record.Workspace, repo) {
			loops = append(loops, observation)
		}
	}
	return loops, problems
}

// sameFolder reports whether two paths name one folder, whichever way each was spelled.
func sameFolder(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ai, aerr := os.Stat(a)
	bi, berr := os.Stat(b)
	return aerr == nil && berr == nil && os.SameFile(ai, bi)
}
