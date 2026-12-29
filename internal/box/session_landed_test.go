package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
)

// A close that failed or stopped after its commit landed must not depend on
// the branch standing still, and must never lock the session.
func TestSessionClosesTasksOfALandedUpdate(t *testing.T) {
	for _, kind := range []string{"same tip", "commit on top", "signed", "signed and commit on top", "staged again", "amended", "amended and pruned", "reset", "other branch", "refused"} {
		t.Run(kind, func(t *testing.T) {
			cfg, rt, spec := editorFixture(t)
			ctx, host := t.Context(), spec.Repo
			localFixtureGit(t, host, "commit", "-qam", "clean start")
			start := localFixtureGit(t, host, "rev-parse", "HEAD")
			e, err := OpenEditorCheckout(cfg, rt, spec, "")
			if err != nil {
				t.Fatal(err)
			}
			work, key := e.Workspace(), e.Key()
			putHostFile(t, work, "source", "done", 0644)
			localFixtureGit(t, work, "commit", "-qm", "work", "--only", "source")
			tip := localFixtureGit(t, work, "rev-parse", "HEAD")
			g, err := e.Stop(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			putHostFile(t, g.draft.edits.stage.Name(), sessionTasksFile, `[{"task":"first"},{"task":"second"}]`, 0600)
			// The process stops after the first task closed.
			var closed []string
			stopping, stop := context.WithCancel(ctx)
			err = g.PublishSession(WithSessionCompletions(stopping, func(_, at string, _ []string, request json.RawMessage) error {
				if len(closed) == 1 {
					stop()
					return context.Canceled
				}
				closed = append(closed, string(request))
				return nil
			}))
			if err == nil || len(closed) != 1 || localFixtureGit(t, host, "rev-parse", "HEAD") != tip {
				t.Fatalf("the update did not stop between two tasks: %v %v", closed, err)
			}
			sign := func() {
				signed := localFixtureGit(t, host, "commit-tree", tip+"^{tree}", "-p", start, "-m", "signed copy")
				if err := config.WriteFileAtomicMode(filepath.Join(g.draft.edits.stage.Name(), "signed-"+tip), []byte(signed), 0600); err != nil {
					t.Fatal(err)
				}
				localFixtureGit(t, host, "update-ref", "HEAD", signed, tip)
			}
			top := func() {
				putHostFile(t, host, "source", "the person went on", 0644)
				localFixtureGit(t, host, "commit", "-qam", "on top")
			}
			switch kind {
			case "commit on top":
				top()
			case "signed":
				sign()
			case "signed and commit on top":
				sign()
				top()
			case "staged again":
				putHostFile(t, host, "source", "staged", 0644)
				localFixtureGit(t, host, "add", "source")
			case "amended", "amended and pruned":
				localFixtureGit(t, host, "commit", "-q", "--amend", "-m", "the person's words")
				if kind == "amended and pruned" {
					localFixtureGit(t, host, "reflog", "expire", "--expire=now", "--all")
					localFixtureGit(t, host, "gc", "-q", "--prune=now")
				}
			case "reset":
				localFixtureGit(t, host, "reset", "-q", "--soft", start)
			case "other branch":
				localFixtureGit(t, host, "switch", "-qc", "elsewhere")
			}
			head, index := localFixtureGit(t, host, "rev-parse", "HEAD"), localFixtureGit(t, host, "ls-files", "-s")
			err = g.PublishSession(WithSessionCompletions(ctx, func(_, at string, _ []string, request json.RawMessage) error {
				if at != tip {
					t.Errorf("closed at %s, want the published commit %s", at, tip)
				}
				if kind == "refused" {
					return errors.New("claimed by someone else")
				}
				closed = append(closed, string(request))
				return nil
			}))
			if localFixtureGit(t, host, "rev-parse", "HEAD") != head || localFixtureGit(t, host, "ls-files", "-s") != index {
				t.Fatal("closing a task changed the project's Git")
			}
			gone := kind == "reset" || strings.HasPrefix(kind, "amended")
			if kind == "other branch" {
				if err == nil || len(closed) != 1 {
					t.Fatalf("closed a task whose commit is not in the branch: %v %v", closed, err)
				}
				if err := g.Close(); err != nil {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			left, err := g.UnfinishedTasks()
			if err != nil {
				t.Fatal(err)
			}
			if kind == "refused" {
				if len(left) != 1 || left[0].Reason != "claimed by someone else" || string(left[0].Request) != `{"task":"second"}` {
					t.Fatalf("the refused request is not saved: %+v", left)
				}
			} else if gone {
				if len(closed) != 1 || len(left) != 1 || left[0].Retries != 0 || !strings.Contains(left[0].Reason, "no longer in your branch") || string(left[0].Request) != `{"task":"second"}` {
					t.Fatalf("the commit is gone: closed %v, left %+v", closed, left)
				}
			} else if len(left) != 0 || len(closed) != 2 || closed[1] != `{"task":"second"}` {
				t.Fatalf("tasks closed: %v, left: %+v", closed, left)
			}
			if err := g.Close(); err != nil {
				t.Fatal(err)
			}
			// The session goes on, and still knows what it could not close.
			e, err = OpenEditorCheckout(cfg, rt, spec, key)
			if err != nil {
				t.Fatalf("the session cannot reopen: %v", err)
			}
			if got := len(e.g.draft.record.Unfinished); got != len(left) {
				t.Fatalf("the checkpoint keeps %d requests, want %d", got, len(left))
			}
			if gone {
				// Its next commit lands on the person's version.
				putHostFile(t, e.Workspace(), "later", "more", 0644)
				localFixtureGit(t, e.Workspace(), "add", "later")
				localFixtureGit(t, e.Workspace(), "commit", "-qm", "later")
			}
			if g, err = e.Stop(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if gone {
				if err := g.PublishSession(ctx); err != nil {
					t.Fatal(err)
				}
				if got := localFixtureGit(t, host, "rev-parse", "HEAD~1"); got != head {
					t.Fatalf("published on %s, want %s", got, head)
				}
			}
			if err := g.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A close can fail because another process is at work on the task, or the disk
// is full. co:op tries again, also after the session went on, but not forever
// and only while the commit is in the project.
func TestSessionTriesAPassingCloseFailureAgain(t *testing.T) {
	for _, kind := range []string{"passes", "never passes", "refused later", "amended", "other branch"} {
		t.Run(kind, func(t *testing.T) {
			cfg, rt, spec := editorFixture(t)
			ctx, host := t.Context(), spec.Repo
			localFixtureGit(t, host, "commit", "-qam", "clean start")
			e, err := OpenEditorCheckout(cfg, rt, spec, "")
			if err != nil {
				t.Fatal(err)
			}
			key := e.Key()
			putHostFile(t, e.Workspace(), "source", "done", 0644)
			localFixtureGit(t, e.Workspace(), "commit", "-qm", "work", "--only", "source")
			tip := localFixtureGit(t, e.Workspace(), "rev-parse", "HEAD")
			g, err := e.Stop(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			putHostFile(t, g.draft.edits.stage.Name(), sessionTasksFile, `[{"task":"one"}]`, 0600)
			calls, answer := 0, error(PassingFailure{errors.New("another process holds it")})
			publish := func() {
				t.Helper()
				if err := g.PublishSession(WithSessionCompletions(ctx, func(_, at string, _ []string, request json.RawMessage) error {
					if calls++; at != tip || string(request) != `{"task":"one"}` {
						t.Errorf("closed %s at %s, want %s", request, at, tip)
					}
					return answer
				})); err != nil {
					t.Fatal(err)
				}
			}
			publish()
			if left, err := g.UnfinishedTasks(); err != nil || calls != 1 || len(left) != 1 || left[0].Retries != taskCloseRetries {
				t.Fatalf("after the first attempt: %+v %v, %d calls", left, err, calls)
			}
			if err := g.Close(); err != nil {
				t.Fatal(err)
			}
			if rows, err := SavedWorks(ctx, host); err != nil || len(rows) != 1 || !rows[0].Landed || rows[0].Refused || rows[0].Reason == "" {
				t.Fatalf("saved work: %+v %v", rows, err)
			}
			// The session goes on with more turns.
			turn := func() []UnfinishedTask {
				t.Helper()
				if e, err = OpenEditorCheckout(cfg, rt, spec, key); err != nil {
					t.Fatal(err)
				}
				if g, err = e.Stop(ctx, nil); err != nil {
					t.Fatal(err)
				}
				publish()
				left := slices.Clone(g.draft.record.Unfinished)
				if err := g.Close(); err != nil {
					t.Fatal(err)
				}
				return left
			}
			if left := turn(); calls != 2 || len(left) != 1 || left[0].Retries != taskCloseRetries-1 {
				t.Fatalf("after another turn: %+v, %d calls", left, calls)
			}
			switch kind {
			case "passes":
				answer = nil
				if left := turn(); calls != 3 || len(left) != 0 {
					t.Fatalf("not closed: %+v, %d calls", left, calls)
				}
				if turn(); calls != 3 {
					t.Fatal("closed it twice")
				}
				return
			case "never passes":
				if g, err = OpenSavedSession(ctx, cfg, rt, host, key); err != nil {
					t.Fatal(err)
				}
				for range taskCloseRetries + 3 {
					publish()
				}
				if err := g.Close(); err != nil {
					t.Fatal(err)
				}
				if calls != 1+taskCloseRetries {
					t.Fatalf("%d attempts, want %d", calls, 1+taskCloseRetries)
				}
			case "refused later":
				answer = errors.New("claimed by someone else")
				if left := turn(); calls != 3 || len(left) != 1 || left[0].Retries != 0 || left[0].Reason != answer.Error() {
					t.Fatalf("refusal: %+v, %d calls", left, calls)
				}
			case "amended":
				localFixtureGit(t, host, "commit", "-q", "--amend", "-m", "the person's words")
				if left := turn(); calls != 2 || len(left) != 1 || left[0].Retries != 0 || !strings.Contains(left[0].Reason, "no longer in your branch") {
					t.Fatalf("a commit that is gone: %+v, %d calls", left, calls)
				}
			case "other branch":
				// It can come back, so this costs no attempt.
				if g, err = OpenSavedSession(ctx, cfg, rt, host, key); err != nil {
					t.Fatal(err)
				}
				localFixtureGit(t, host, "switch", "-qc", "elsewhere")
				_ = g.PublishSession(WithSessionCompletions(ctx, func(string, string, []string, json.RawMessage) error { calls++; return nil }))
				if left := g.draft.record.Unfinished; calls != 2 || len(left) != 1 || left[0].Retries != taskCloseRetries-1 {
					t.Fatalf("on another branch: %+v, %d calls", left, calls)
				}
				if err := g.Close(); err != nil {
					t.Fatal(err)
				}
				return
			}
			if rows, err := SavedWorks(ctx, host); err != nil || len(rows) != 1 || !rows[0].Refused {
				t.Fatalf("saved work at the end: %+v %v", rows, err)
			}
		})
	}
}

func TestSessionRetryDoesNotPublishLaterWork(t *testing.T) {
	for _, parked := range []bool{false, true} {
		t.Run(fmt.Sprint("parked=", parked), func(t *testing.T) {
			cfg, rt, spec := editorFixture(t)
			ctx, host := t.Context(), spec.Repo
			localFixtureGit(t, host, "commit", "-qam", "clean start")
			e, err := OpenEditorCheckout(cfg, rt, spec, "")
			if err != nil {
				t.Fatal(err)
			}
			key := e.Key()
			putHostFile(t, e.Workspace(), "source", "done", 0644)
			localFixtureGit(t, e.Workspace(), "commit", "-qm", "work", "--only", "source")
			g, err := e.Stop(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			putHostFile(t, g.draft.edits.stage.Name(), sessionTasksFile, `[{"task":"one"},{"task":"two"}]`, 0600)
			if err := g.PublishSession(WithSessionCompletions(ctx, func(_, _ string, _ []string, request json.RawMessage) error {
				if string(request) == `{"task":"one"}` {
					return errors.New("refused")
				}
				return PassingFailure{errors.New("busy")}
			})); err != nil {
				t.Fatal(err)
			}
			head := localFixtureGit(t, host, "rev-parse", "HEAD")
			if parked {
				if err := g.Close(); err != nil {
					t.Fatal(err)
				}
				e, err = OpenEditorCheckout(cfg, rt, spec, key)
				if err != nil {
					t.Fatal(err)
				}
				g, err = e.Stop(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				putHostFile(t, g.dir, "source", "next", 0644)
				localFixtureGit(t, g.dir, "commit", "-qm", "next", "--only", "source")
			}
			defer g.Close()
			var calls []string
			err = g.RetrySessionTasks(WithSessionCompletions(ctx, func(_, _ string, _ []string, request json.RawMessage) error {
				calls = append(calls, string(request))
				return nil
			}))
			if err != nil || !slices.Equal(calls, []string{`{"task":"two"}`}) || head != localFixtureGit(t, host, "rev-parse", "HEAD") {
				t.Fatalf("retried unrelated work: %v, %v", calls, err)
			}
			assertSource(t, host, "source", "done")
		})
	}
}
