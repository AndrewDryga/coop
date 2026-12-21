package forkctl

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// LogsOptions takes the options coop loop logs and coop fork logs share, -f/--follow, --all (a follow
// starts at the first run, not the latest) and --task <id>, and returns every other word in order for
// the command to judge. example shows --task with a value.
func LogsOptions(args []string, command, example string) (follow, all bool, task string, rest []string, err error) {
	for i := 0; i < len(args); i++ {
		switch x := args[i]; {
		case x == "-f" || x == "--follow":
			follow = true
		case x == "--all":
			all = true
		case x == "--task" || strings.HasPrefix(x, "--task="):
			if task != "" {
				return false, false, "", nil, ui.RepeatedOption("--task", command)
			}
			value, inline := strings.CutPrefix(x, "--task=")
			if !inline {
				value = ""
				if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
					i++
					value = args[i]
				}
			}
			if value == "" {
				return false, false, "", nil, ui.MissingOptionValue("--task", command, example)
			}
			task = value
		default:
			rest = append(rest, x)
		}
	}
	return follow, all, task, rest, nil
}

// LogTaskAttempts checks the id of coop loop logs --task and coop fork logs --task, for the log at
// logPath: it reports whether the log holds attempts of task id, and refuses an id that neither the
// log nor the project's task queues know, naming it. A task still waiting in a queue is known, so
// --follow can wait for its first attempt.
func LogTaskAttempts(cfg *config.Config, repo, logPath, id, command string) (bool, error) {
	if attempts, err := logHasAttempts(logPath, id); err != nil || attempts {
		return attempts, err
	}
	queues, err := tasks.TaskQueues(cfg, repo, nil)
	if err != nil {
		return false, err
	}
	for _, queue := range queues {
		if _, ok, err := tasks.CurrentTask(filepath.Join(repo, queue), id); err != nil {
			return false, err
		} else if ok {
			return false, nil
		}
	}
	return false, &ui.UsageError{
		Headline: fmt.Sprintf("No task %q in this project", id),
		Cause:    "--task takes a whole task ID.",
		Rows:     [][2]string{{"See the tasks:", "coop tasks"}, {"Help:", ui.HelpCommand(command)}},
	}
}

// logHasAttempts reports whether the log at logPath, if there is one, marks an attempt of task id.
func logHasAttempts(logPath, id string) (bool, error) {
	f, err := forkspace.OpenStateFile(logPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	marks, err := forkspace.ReadAttemptMarks(logPath, info)
	if err != nil {
		return false, fmt.Errorf("read where task attempts begin in %s: %w", logPath, err)
	}
	return slices.ContainsFunc(marks, func(mark forkspace.AttemptMark) bool { return mark.Task == id }), nil
}

// forkTaskLog is coop fork logs <name> --task <id>: the attempts of task id in fork name's log.
func (c *Control) forkTaskLog(repo, name, id string, follow bool) (int, error) {
	path := forkspace.LogPath(repo, name)
	attempts, err := LogTaskAttempts(c.cfg, repo, path, id, "coop fork logs")
	if usage := (*ui.UsageError)(nil); errors.As(err, &usage) {
		return 2, err
	} else if err != nil {
		return 1, err
	}
	opened, err := StreamTaskLog(path, id, follow, os.Stdout)
	switch {
	case err != nil:
		return 1, forkLogError(repo, name, err)
	case !opened:
		ui.Note("Fork %s has no log output yet.", name)
	case !attempts:
		ui.Note("Fork %s's log has no attempt of task %s yet.", name, id)
	}
	return 0, nil
}

// StreamTaskLog prints the parts of the log at path that attempts of task id wrote, following the log
// when follow, and reports whether there was a log; a missing one is not an error. The marks beside
// the log say where each part begins (forkspace.ReadAttemptMarks). Output before the first mark, from
// a Coop that kept none, is no task's.
func StreamTaskLog(path, id string, follow bool, w io.Writer) (bool, error) {
	f, err := forkspace.OpenStateFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	defer f.Close()
	buf := make([]byte, logChunkLimit)
	var pos int64
	gone := newFollowEnd(w)
	for {
		info, err := f.Stat()
		if err != nil {
			return true, err
		}
		// The marks are read after the size: a part's mark is written before its first byte, so they
		// name every part that begins in the bytes the log held then.
		marks, err := forkspace.ReadAttemptMarks(path, info)
		if err != nil {
			return true, err
		}
		for pos < info.Size() {
			n, readErr := f.ReadAt(buf[:min(int64(len(buf)), info.Size()-pos)], pos)
			if err := writeTaskParts(w, buf[:n], pos, marks, id); err != nil {
				return true, err
			}
			pos += int64(n)
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				return true, readErr
			}
			if n == 0 {
				break // the log was made shorter since its size was read
			}
		}
		if !follow || gone.ended(f) {
			return true, nil
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// writeTaskParts writes the bytes of data, which starts at offset base of the log, that marks give to
// task id: each mark's part runs to the next mark.
func writeTaskParts(w io.Writer, data []byte, base int64, marks []forkspace.AttemptMark, id string) error {
	end := base + int64(len(data))
	for i, mark := range marks {
		if mark.Task != id {
			continue
		}
		next := end
		if i+1 < len(marks) {
			next = min(marks[i+1].Offset, end)
		}
		if from := max(mark.Offset, base); from < next {
			if _, err := w.Write(data[from-base : next-base]); err != nil {
				return err
			}
		}
	}
	return nil
}
