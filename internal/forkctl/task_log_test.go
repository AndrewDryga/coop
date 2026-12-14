package forkctl

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
	"github.com/AndrewDryga/coop/internal/ui"
)

// taskLog is a log in a project's records folder, written the way a loop worker writes it: each
// part's mark through the log's attempt marker, then its output.
type taskLog struct {
	t      *testing.T
	path   string
	file   *os.File
	marker *forkspace.AttemptMarker
}

func newTaskLog(t *testing.T, repo, path string) *taskLog {
	t.Helper()
	if err := forkspace.EnsureStateDir(repo); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	marker, err := forkspace.OpenAttemptMarker(repo, path, f)
	if err != nil {
		t.Fatal(err)
	}
	return &taskLog{t, path, f, marker}
}

func (l *taskLog) part(task, output string) {
	l.t.Helper()
	if err := l.marker.Mark(task); err != nil {
		l.t.Fatal(err)
	}
	if _, err := l.file.WriteString(output); err != nil {
		l.t.Fatal(err)
	}
}

// Two tasks take turns, a task's second attempt coming after another task's first. Each task's view
// holds only its own attempts, a long one read in several chunks whole, and nothing of the run's
// start or its final review.
func TestStreamTaskLogPrintsOnlyThatTasksAttempts(t *testing.T) {
	repo := t.TempDir()
	log := newTaskLog(t, repo, forkspace.LoopLogPath(repo))
	long := strings.Repeat("b", 2*logChunkLimit+3) + "\n"
	log.part("", "Using built-in defaults\n")
	log.part("alpha", "Task 1 - Attempt 1\nalpha works\n")
	log.part("beta", "Task 2 - Attempt 1\n"+long)
	log.part("alpha", "Task 1 - Attempt 2\nalpha again\n")
	log.part("", "Final review\n")
	for id, want := range map[string]string{
		"alpha": "Task 1 - Attempt 1\nalpha works\nTask 1 - Attempt 2\nalpha again\n",
		"beta":  "Task 2 - Attempt 1\n" + long,
		"gamma": "",
	} {
		var buf bytes.Buffer
		if opened, err := StreamTaskLog(log.path, id, false, &buf); err != nil || !opened {
			t.Fatalf("StreamTaskLog(%s) = (opened %v, %v)", id, opened, err)
		}
		if got := buf.String(); got != want {
			t.Errorf("StreamTaskLog(%s) printed %d bytes %.80q, want %d bytes %.80q", id, len(got), got, len(want), want)
		}
	}
	// A log from before marks were kept has none, so no part of it is a task's.
	old := filepath.Join(t.TempDir(), "old.log")
	if err := os.WriteFile(old, []byte("Task 1 - Attempt 1\nalpha works\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if opened, err := StreamTaskLog(old, "alpha", false, &buf); err != nil || !opened || buf.Len() != 0 {
		t.Errorf("StreamTaskLog(unmarked) = (opened %v, %v) printing %q, want nothing", opened, err, buf.String())
	}
	if opened, err := StreamTaskLog(filepath.Join(t.TempDir(), "missing.log"), "alpha", false, &buf); err != nil || opened {
		t.Errorf("StreamTaskLog(missing) = (opened %v, %v), want no log and no error", opened, err)
	}
}

// lockedBuffer is written by the follower while the test reads it; it fails writes once closed, so
// the follower returns when the test is done.
type lockedBuffer struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	closed atomic.Bool
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	if b.closed.Load() {
		return 0, errors.New("closed")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Followed, a task's view prints each attempt as it is written, the next one included, and skips the
// attempts of other tasks in between.
func TestStreamTaskLogFollowsOneTask(t *testing.T) {
	repo := t.TempDir()
	log := newTaskLog(t, repo, forkspace.LogPath(repo, "perf"))
	log.part("", "Using built-in defaults\n")
	log.part("alpha", "alpha works\n")
	out := &lockedBuffer{}
	done := make(chan error, 1)
	go func() {
		_, err := StreamTaskLog(log.path, "alpha", true, out)
		done <- err
	}()
	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(wait.Deadline)
		for !strings.Contains(out.String(), want) {
			if time.Now().After(deadline) {
				t.Fatalf("the follower printed %q, never %q", out.String(), want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitFor("alpha works\n")
	log.part("beta", "beta works\n")
	log.part("alpha", "alpha again\n")
	waitFor("alpha again\n")
	if got := out.String(); got != "alpha works\nalpha again\n" {
		t.Fatalf("the follower printed %q, want only alpha's attempts", got)
	}
	out.closed.Store(true)
	log.part("alpha", "the end\n")
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the follower ended without the write error")
		}
	case <-time.After(wait.Deadline):
		t.Fatal("the follower did not return after its output closed")
	}
}

func TestLogsOptions(t *testing.T) {
	for _, c := range []struct {
		args        []string
		follow, all bool
		task, rest  string
		wantErr     string
	}{
		{args: []string{"--task", "alpha", "-f"}, follow: true, task: "alpha"},
		{args: []string{"myfork", "--all", "-f"}, follow: true, all: true, rest: "myfork"},
		{args: []string{"myfork", "--task=alpha", "--follow"}, follow: true, task: "alpha", rest: "myfork"},
		{args: []string{"--task"}, wantErr: `Missing value for "--task"`},
		{args: []string{"--task", "--follow"}, wantErr: `Missing value for "--task"`},
		{args: []string{"--task="}, wantErr: `Missing value for "--task"`},
		{args: []string{"--task", "alpha", "--task", "beta"}, wantErr: `Option "--task" can only be used once`},
		{args: []string{"--tail"}, rest: "--tail"},
	} {
		follow, all, task, rest, err := LogsOptions(c.args, "coop loop logs", "coop loop logs --task my-task")
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("LogsOptions(%q) = %v, want %q", c.args, err, c.wantErr)
			}
			continue
		}
		if err != nil || follow != c.follow || all != c.all || task != c.task || strings.Join(rest, " ") != c.rest {
			t.Errorf("LogsOptions(%q) = (%v, %v, %q, %q, %v), want (%v, %v, %q, %q)", c.args, follow, all, task, rest, err, c.follow, c.all, c.task, c.rest)
		}
	}
}

// A task is known when the log holds its attempts or a task queue holds it, so --follow can wait for
// a queued task's first attempt. Any other id is refused by name, as rejected input.
func TestLogTaskAttemptsRefusesAnUnknownID(t *testing.T) {
	repo := t.TempDir()
	root := filepath.Join(repo, tasks.TasksRoot)
	if err := tasks.ScaffoldStateDirs(root); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(root, tasks.StateTodo, "queued", "task.md"), "# Queued\n")
	log := newTaskLog(t, repo, forkspace.LoopLogPath(repo))
	log.part("worked", "worked once\n")
	cfg := &config.Config{RepoOverride: repo}
	for id, want := range map[string]bool{"worked": true, "queued": false} {
		if attempts, err := LogTaskAttempts(cfg, repo, log.path, id, "coop loop logs"); err != nil || attempts != want {
			t.Errorf("LogTaskAttempts(%s) = (%v, %v), want (%v, nil)", id, attempts, err, want)
		}
	}
	_, err := LogTaskAttempts(cfg, repo, log.path, "nope", "coop loop logs")
	var usage *ui.UsageError
	if !errors.As(err, &usage) || !strings.Contains(err.Error(), `No task "nope"`) {
		t.Fatalf("LogTaskAttempts(nope) = %v, want a usage error naming it", err)
	}
}

// coop fork logs <name> --task prints that task's attempts from the fork's log; --task needs the
// fork, and an unknown id is rejected input.
func TestForkLogsTaskShowsOneTask(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	forkFolder(t, repo, "perf")
	log := newTaskLog(t, repo, forkspace.LogPath(repo, "perf"))
	log.part("", "Using built-in defaults\n")
	log.part("alpha", "alpha works\n")
	log.part("beta", "beta works\n")
	c := &Control{cfg: &config.Config{RepoOverride: repo}}
	var code int
	var err error
	out := captureStdout(t, func() { code, err = c.ForkLogs([]string{"perf", "--task", "beta"}) })
	if code != 0 || err != nil || out != "beta works\n" {
		t.Fatalf("coop fork logs perf --task beta = (%d, %v) printing %q, want only beta's attempt", code, err, out)
	}
	for _, c2 := range []struct {
		args []string
		want string
	}{
		{[]string{"--task", "beta"}, `Missing fork name for "coop fork logs"`},
		{[]string{"perf", "--task", "nope"}, `No task "nope"`},
	} {
		if code, err := c.ForkLogs(c2.args); code != 2 || err == nil || !strings.Contains(err.Error(), c2.want) {
			t.Errorf("coop fork logs %s = (%d, %v), want usage error %q", strings.Join(c2.args, " "), code, err, c2.want)
		}
	}
}
