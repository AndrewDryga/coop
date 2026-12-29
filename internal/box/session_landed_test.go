package box

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
)

// A close that failed or stopped after its commit landed must not depend on
// the branch standing still, and must never lock the session.
func TestSessionClosesTasksOfALandedUpdate(t *testing.T) {
	for _, kind := range []string{"same tip", "commit on top", "signed", "signed and commit on top", "staged again", "reset", "other branch", "refused"} {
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
			if kind == "reset" || kind == "other branch" {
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
			if g, err = e.Stop(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if err := g.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
