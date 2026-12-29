package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/taskmcp"
	"github.com/AndrewDryga/coop/internal/tasks"
)

type savedSession struct {
	a          *app
	repo, root string
	key        string
	git        func(...string)
	g          *box.GateCheckout
	private    string
	end        func() int // stops the process the claim names
}

// newSavedSession commits work for task "one" in a private checkout and asks
// to complete it, without publishing.
func newSavedSession(t *testing.T, file, content string) *savedSession {
	t.Helper()
	a, _ := servicesProject(t, "", "")
	a.rt, a.rtSet = runtime.Runtime{Name: fakeDocker(t)}, true
	t.Setenv(tasks.TestLeaseAuthorityRootEnv, t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	repo, git := gitRepo(t)
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	a.cfg.RepoOverride, a.cfg.LocalDir = repo, t.TempDir()
	writeHostFileFixture(t, filepath.Join(repo, "note.txt"), "base\n")
	writeHostFileFixture(t, filepath.Join(repo, ".claude/settings.json"), "{}")
	git("add", "note.txt", ".claude/settings.json")
	git("commit", "-qm", "base")
	s := &savedSession{a: a, repo: repo, root: filepath.Join(repo, ".agent", "tasks"), git: func(args ...string) { git(args...) }}
	if err := tasks.ScaffoldStateDirs(s.root); err != nil {
		t.Fatal(err)
	}
	writeHostFileFixture(t, filepath.Join(s.root, tasks.StateTodo, "one", "task.md"), "---\nid: one\ntitle: Test\nlabels: []\nupdated: 2026-09-10T00:00:00Z\n---\n\n# Test\n\n## Subtasks\n- [x] works\n")
	owner := exec.Command("sleep", "120")
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	s.end = sync.OnceValue(func() int { _ = owner.Process.Kill(); _ = owner.Wait(); return owner.Process.Pid })
	t.Cleanup(func() { s.end() })
	server, err := newSessionTaskTools(a.cfg, repo, "claude", owner.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	actor := *server.(*taskmcp.Server).Authority().Session
	spec := box.RunSpec{Repo: repo, ActivityRepo: repo, ActivityKind: forkspace.ExecutionInteractive, Ctx: t.Context(), TaskTools: server, AgentCommand: true}
	g, run, saved, err := box.OpenSessionCheckout(a.cfg, a.rt, spec, box.SessionCheckpoint{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	s.g, s.key, s.private = g, saved.Key, run.Repo
	write, _, err := g.SessionTaskWriter()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.ClaimSessionTask(s.root, s.task(t), actor); err != nil {
		t.Fatal(err)
	}
	writeHostFileFixture(t, filepath.Join(run.Repo, file), content)
	git("-C", run.Repo, "add", file)
	git("-C", run.Repo, "-c", "user.name=Session", "-c", "user.email=test@example.org", "commit", "-qm", "work\n\nCoop-Task: one")
	intent, err := tasks.PrepareSessionCompletion(s.root, s.task(t), actor, forkspace.GitOut(run.Repo, "rev-parse", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(intent)
	if err == nil {
		err = write(data)
	}
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *savedSession) task(t *testing.T) tasks.Item {
	t.Helper()
	item, ok, err := tasks.CurrentTask(s.root, "one")
	if !ok || err != nil {
		t.Fatalf("read task: %v", err)
	}
	return item
}

func (s *savedSession) saved(t *testing.T) []statusSavedWork {
	t.Helper()
	rows, err := statusSavedWorkOf(s.repo)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func (s *savedSession) note(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.repo, "note.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestSavedSessionLandsOnceItCan(t *testing.T) {
	s := newSavedSession(t, "note.txt", "session\n")
	writeHostFileFixture(t, filepath.Join(s.repo, "note.txt"), "person\n")
	if _, err := s.a.publishStoppedSession(t.Context(), s.repo, s.g); err == nil {
		t.Fatal("published over the person's edit")
	}
	if rows := s.saved(t); len(rows) != 0 {
		t.Fatalf("listed a checkout in use: %+v", rows)
	}
	before := box.SavedWorkStamp(s.repo)
	if err := s.g.Close(); err != nil {
		t.Fatal(err)
	}
	if box.SavedWorkStamp(s.repo) == before {
		t.Fatal("a watch cannot see that the session stopped")
	}
	head := forkspace.GitOut(s.repo, "rev-parse", "HEAD")
	for range 2 {
		s.a.retrySavedSessions(t.Context(), s.repo, nil)
		rows := s.saved(t)
		if len(rows) != 1 || rows[0].Checkout != s.key || rows[0].Reason == "" || rows[0].Landed || rows[0].Approval ||
			len(rows[0].Tasks) != 1 || rows[0].Tasks[0] != (statusSavedTask{Queue: s.root, ID: "one", Finished: true}) {
			t.Fatalf("saved work: %+v", rows)
		}
		if s.note(t) != "person\n" || forkspace.GitOut(s.repo, "rev-parse", "HEAD") != head || s.task(t).State != tasks.StateInProgress {
			t.Fatal("a retry changed the project")
		}
	}
	if code, err := s.a.publishCheckout([]string{s.key}); code != 1 || err == nil {
		t.Fatalf("explicit retry: %d %v", code, err)
	}
	s.git("checkout", "--", "note.txt")
	s.a.retrySavedSessions(t.Context(), s.repo, func(key string) bool { return key == s.key })
	if s.note(t) != "base\n" {
		t.Fatal("retried a skipped checkout")
	}
	s.a.retrySavedSessions(t.Context(), s.repo, nil)
	if s.note(t) != "session\n" || s.task(t).State != tasks.StateDone {
		t.Fatalf("not landed: %q %s %+v", s.note(t), s.task(t).State, s.saved(t))
	}
	if rows := s.saved(t); len(rows) != 0 {
		t.Fatalf("still listed: %+v", rows)
	}
	head = forkspace.GitOut(s.repo, "rev-parse", "HEAD")
	if code, err := s.a.publishCheckout([]string{s.key}); code != 0 || err != nil || forkspace.GitOut(s.repo, "rev-parse", "HEAD") != head {
		t.Fatalf("second publication: %d %v", code, err)
	}
}

func TestSavedSessionNeverTried(t *testing.T) {
	s := newSavedSession(t, "new.txt", "session\n")
	s.a.retrySavedSessions(t.Context(), s.repo, nil)
	if s.task(t).State != tasks.StateInProgress {
		t.Fatal("published a running session")
	}
	if code, err := s.a.publishCheckout([]string{s.key}); code != 1 || err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("running session: %d %v", code, err)
	}
	if err := s.g.Close(); err != nil {
		t.Fatal(err)
	}
	s.a.retrySavedSessions(t.Context(), s.repo, nil)
	if s.task(t).State != tasks.StateInProgress {
		t.Fatal("took a checkout its editor may be reopening")
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(forkspace.StateDir(s.repo), "local-sessions", s.key, "draft.json"), old, old); err != nil {
		t.Fatal(err)
	}
	s.a.retrySavedSessions(t.Context(), s.repo, nil)
	if s.task(t).State != tasks.StateDone || forkspace.GitOut(s.repo, "show", "HEAD:new.txt") != "session" {
		t.Fatalf("not landed: %+v", s.saved(t))
	}
}

func TestSavedSessionWaitsForApproval(t *testing.T) {
	s := newSavedSession(t, ".claude/settings.json", `{"env":{"TEST":"on"}}`)
	head := forkspace.GitOut(s.repo, "rev-parse", "HEAD")
	if _, err := s.a.publishStoppedSession(t.Context(), s.repo, s.g); !errors.Is(err, box.ErrSessionApproval) {
		t.Fatalf("publish: %v", err)
	}
	if err := s.g.Close(); err != nil {
		t.Fatal(err)
	}
	s.a.retrySavedSessions(t.Context(), s.repo, nil)
	rows := s.saved(t)
	if len(rows) != 1 || !rows[0].Approval || forkspace.GitOut(s.repo, "rev-parse", "HEAD") != head || s.task(t).State != tasks.StateInProgress {
		t.Fatalf("approval: %+v", rows)
	}
	if doc, _ := approveJSONRun(t, s.a); doc.HostFiles == nil {
		t.Fatal("the retry dropped the invitation")
	}
	// An explicit attempt gets the same answer, never the change.
	if code, err := s.a.publishCheckout([]string{s.key}); code != 1 || !errors.Is(err, box.ErrSessionApproval) || forkspace.GitOut(s.repo, "rev-parse", "HEAD") != head {
		t.Fatalf("explicit: %d %v", code, err)
	}
}

func TestEditorRetriesSavedSessions(t *testing.T) {
	s := newSavedSession(t, "note.txt", "session\n")
	writeHostFileFixture(t, filepath.Join(s.repo, "note.txt"), "person\n")
	if _, err := s.a.publishStoppedSession(t.Context(), s.repo, s.g); err == nil {
		t.Fatal("published over the person's edit")
	}
	if err := s.g.Close(); err != nil {
		t.Fatal(err)
	}
	s.a.editor = &editorSession{project: s.repo}
	s.a.startSavedRetries(t.Context())
	s.a.editor.stopRetries()
	if s.note(t) != "person\n" || len(s.saved(t)) != 1 {
		t.Fatal("the retry changed the project")
	}
	s.git("checkout", "--", "note.txt")
	s.a.startSavedRetries(t.Context())
	for deadline := time.Now().Add(20 * time.Second); s.task(t).State != tasks.StateDone; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the editor start did not retry: %+v", s.saved(t))
		}
	}
	if _, err := s.a.finishEditor(nil, true); err != nil {
		t.Fatal(err)
	}
	if s.note(t) != "session\n" || len(s.saved(t)) != 0 {
		t.Fatalf("not finished: %+v", s.saved(t))
	}
}

// A queue read frees an ended session's tasks, except one whose work still
// waits in the saved checkout. That one closes under its claim once it lands.
func TestSavedWorkKeepsItsClaim(t *testing.T) {
	s := newSavedSession(t, "note.txt", "session\n")
	writeHostFileFixture(t, filepath.Join(s.repo, "note.txt"), "person\n")
	if _, err := s.a.publishStoppedSession(t.Context(), s.repo, s.g); err == nil {
		t.Fatal("published over the person's edit")
	}
	if err := s.g.Close(); err != nil {
		t.Fatal(err)
	}
	owner := s.end()
	s.a.readStatus(s.repo, []string{s.root}, nil)
	if record, owned, err := tasks.ReadTaskOwnerRecord(s.root, "one"); err != nil || !owned || record.ActorPID != owner {
		t.Fatalf("freed a task whose work is saved: %+v %t %v", record, owned, err)
	}
	if doc := s.a.readStatus(s.repo, []string{s.root}, nil); len(doc.SavedWork) != 1 || doc.SavedWork[0].Tasks[0].ID != "one" {
		t.Fatalf("status: %+v", doc.SavedWork)
	}
	s.git("checkout", "--", "note.txt")
	s.a.retrySavedSessions(t.Context(), s.repo, nil)
	if s.note(t) != "session\n" || s.task(t).State != tasks.StateDone {
		t.Fatalf("not landed: %s %+v", s.task(t).State, s.saved(t))
	}
}

// Once the person frees the task, another agent can do it again. The saved
// version then lands only when the person asks for it.
func TestSavedWorkOfAFreedTaskWaitsForThePerson(t *testing.T) {
	s := newSavedSession(t, "note.txt", "session\n")
	writeHostFileFixture(t, filepath.Join(s.repo, "note.txt"), "person\n")
	if _, err := s.a.publishStoppedSession(t.Context(), s.repo, s.g); err == nil {
		t.Fatal("published over the person's edit")
	}
	if err := s.g.Close(); err != nil {
		t.Fatal(err)
	}
	s.end()
	if code, err := tasks.CmdTasksFolder(s.repo, s.root, []string{"release", "one"}); code != 0 || err != nil {
		t.Fatalf("release: %d %v", code, err)
	}
	s.git("checkout", "--", "note.txt")
	s.a.retrySavedSessions(t.Context(), s.repo, nil)
	if s.note(t) != "base\n" || len(s.saved(t)) != 1 {
		t.Fatalf("published superseded work: %q", s.note(t))
	}
	// A loop that took the task again holds only its lease.
	todo, taken := filepath.Join(s.root, tasks.StateTodo, "one"), filepath.Join(s.root, tasks.StateInProgress, "one")
	if err := os.Rename(todo, taken); err != nil {
		t.Fatal(err)
	}
	lease, _, err := tasks.TryTaskLease(s.root, s.task(t), tasks.TaskLeaseOwner{RunID: "loop"})
	if err != nil || lease == nil {
		t.Fatalf("lease: %v", err)
	}
	s.a.retrySavedSessions(t.Context(), s.repo, nil)
	if s.note(t) != "base\n" || len(s.saved(t)) != 1 {
		t.Fatalf("published over a running loop's task: %q", s.note(t))
	}
	if err := errors.Join(lease.Release(), os.Rename(taken, todo)); err != nil {
		t.Fatal(err)
	}
	patch, err := box.SavedSessionPatch(t.Context(), s.repo, s.key)
	if err != nil || !strings.Contains(string(patch), "+session") || !strings.Contains(string(patch), "Coop-Task: one") {
		t.Fatalf("patch: %v\n%s", err, patch)
	}
	if code, err := s.a.publishCheckout([]string{s.key}); code != 0 || err != nil || s.note(t) != "session\n" || s.task(t).State != tasks.StateTodo {
		t.Fatalf("explicit: %d %v, note %q", code, err, s.note(t))
	}
}

// Another process can hold the task's lease while its commit lands. The close
// is tried again once that process is done, and the claim waits for it.
func TestSavedSessionClosesATaskThatWasBusy(t *testing.T) {
	s := newSavedSession(t, "note.txt", "session\n")
	lease, _, err := tasks.TryTaskLease(s.root, s.task(t), tasks.TaskLeaseOwner{RunID: "other"})
	if err != nil || lease == nil {
		t.Fatalf("lease: %v", err)
	}
	if _, err := s.a.publishStoppedSession(t.Context(), s.repo, s.g); err != nil {
		t.Fatal(err)
	}
	if err := s.g.Close(); err != nil {
		t.Fatal(err)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	s.end()
	s.a.readStatus(s.repo, []string{s.root}, nil)
	if rows := s.saved(t); s.note(t) != "session\n" || s.task(t).State != tasks.StateInProgress || len(rows) != 1 || !rows[0].Landed || !strings.Contains(rows[0].Reason, "leased") {
		t.Fatalf("after the busy close: %s %+v", s.task(t).State, rows)
	}
	if _, owned, err := tasks.ReadTaskOwnerRecord(s.root, "one"); err != nil || !owned {
		t.Fatalf("freed a task that co:op still closes: %v", err)
	}
	s.a.retrySavedSessions(t.Context(), s.repo, nil)
	if rows := s.saved(t); s.task(t).State != tasks.StateDone || len(rows) != 0 {
		t.Fatalf("not closed: %s %+v", s.task(t).State, rows)
	}
}

func TestPassingCloseFailures(t *testing.T) {
	for err, want := range map[error]bool{
		tasks.ErrTaskLeased: true,
		&os.PathError{Op: "write", Path: "task.md", Err: syscall.ENOSPC}: true,
		fmt.Errorf("%w: disk", tasks.ErrCompletionWindowSetup):           true,
		&tasks.ExtraBindingsError{Running: true}:                         true,
		&tasks.ExtraBindingsError{Why: "a review"}:                       false,
		tasks.ErrSessionClaimChanged:                                     false,
		&tasks.IncompleteChecklistError{}:                                false,
	} {
		if passingFailure(fmt.Errorf("close: %w", err)) != want {
			t.Errorf("%v: want %t", err, want)
		}
	}
}

// Pre-flight leaves a task alone while its ended session's commits still wait.
func TestPreflightKeepsAClaimWithSavedWork(t *testing.T) {
	s := newSavedSession(t, "note.txt", "session\n")
	writeHostFileFixture(t, filepath.Join(s.repo, "note.txt"), "person\n")
	if _, err := s.a.publishStoppedSession(t.Context(), s.repo, s.g); err == nil {
		t.Fatal("published over the person's edit")
	}
	if err := s.g.Close(); err != nil {
		t.Fatal(err)
	}
	s.end()
	if ids, err := tasks.ReleaseGoneOwners(t.Context(), s.repo, []string{s.root}); err != nil || len(ids) != 0 {
		t.Fatalf("released %v, %v", ids, err)
	}
	s.git("checkout", "--", "note.txt")
	lease, _, err := tasks.TryTaskLease(s.root, s.task(t), tasks.TaskLeaseOwner{RunID: "loop"})
	if err != nil || lease == nil {
		t.Fatalf("lease: %v", err)
	}
	s.a.retrySavedSessions(t.Context(), s.repo, nil)
	if s.note(t) != "base\n" {
		t.Fatal("published while somebody works on the task")
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	s.a.retrySavedSessions(t.Context(), s.repo, nil)
	if s.note(t) != "session\n" || s.task(t).State != tasks.StateDone {
		t.Fatalf("not finished: %q %s", s.note(t), s.task(t).State)
	}
}

// The retry before a loop has a time limit. A task that another process holds
// must not use more of it, nor count as an attempt.
func TestStoppedRetryEndsAtABusyTask(t *testing.T) {
	s := newSavedSession(t, "note.txt", "session\n")
	lease, _, err := tasks.TryTaskLease(s.root, s.task(t), tasks.TaskLeaseOwner{RunID: "other"})
	if err != nil || lease == nil {
		t.Fatalf("lease: %v", err)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	go func() {
		for ctx.Err() == nil {
			if body, _ := os.ReadFile(filepath.Join(s.repo, "note.txt")); string(body) == "session\n" {
				time.Sleep(time.Second) // into the wait for the lease
				stop()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	_, err = s.a.publishStoppedSession(ctx, s.repo, s.g)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
	if left, err := s.g.UnfinishedTasks(); err != nil || len(left) != 0 {
		t.Fatalf("counted a stopped attempt: %+v %v", left, err)
	}
	if err := errors.Join(lease.Release(), s.g.Close()); err != nil {
		t.Fatal(err)
	}
	s.a.retrySavedSessions(t.Context(), s.repo, nil)
	if s.task(t).State != tasks.StateDone {
		t.Fatalf("not closed: %s %+v", s.task(t).State, s.saved(t))
	}
}

func TestSavedSessionDoesNotCloseDroppedCommit(t *testing.T) {
	for _, next := range []string{"reset", "other", "same tree"} {
		t.Run(next, func(t *testing.T) {
			s := newSavedSession(t, "note.txt", "session\n")
			if next == "same tree" {
				s.git("-C", s.private, "-c", "user.name=Session", "-c", "user.email=test@example.org", "commit", "--amend", "-qm", "rewritten\n\nCoop-Task: one")
			} else {
				s.git("-C", s.private, "reset", "--hard", "HEAD^")
				if next == "other" {
					writeHostFileFixture(t, filepath.Join(s.private, "different"), "unrelated")
					s.git("-C", s.private, "add", "different")
					s.git("-C", s.private, "-c", "user.name=Session", "-c", "user.email=test@example.org", "commit", "-qm", "other")
				}
			}
			writeHostFileFixture(t, filepath.Join(s.repo, "outside"), "project")
			s.git("add", "outside")
			s.git("commit", "-qm", "concurrent")
			if _, err := s.a.publishStoppedSession(t.Context(), s.repo, s.g); err != nil {
				t.Fatal(err)
			}
			if next == "same tree" {
				if s.task(t).State != tasks.StateDone || s.note(t) != "session\n" {
					t.Fatal("lost equivalent rewrite")
				}
			} else if s.task(t).State != tasks.StateInProgress || s.note(t) != "base\n" {
				t.Fatalf("closed dropped work: %s %q", s.task(t).State, s.note(t))
			}
		})
	}
}
