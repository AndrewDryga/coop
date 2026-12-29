package box

import (
	"context"
	"slices"
	"testing"
)

// The app can be killed at any point after its box stopped. The commits must
// still be listed, and an attempt that was cut off is no reason of its own.
func TestSavedWorkOfASessionStoppedBeforePublishing(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	host := spec.Repo
	localFixtureGit(t, host, "commit", "-qam", "clean start")
	saved := func() []SavedWork {
		t.Helper()
		rows, err := SavedWorks(t.Context(), host)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	stopped := func(commit bool) *GateCheckout {
		t.Helper()
		e, err := OpenEditorCheckout(cfg, rt, spec, "")
		if err != nil {
			t.Fatal(err)
		}
		if commit {
			putHostFile(t, e.Workspace(), "source", "done", 0644)
			localFixtureGit(t, e.Workspace(), "commit", "-qm", "work\n\nCoop-Task: one", "--only", "source")
		}
		g, err := e.Stop(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	if err := stopped(false).Close(); err != nil {
		t.Fatal(err)
	}
	if rows := saved(); len(rows) != 0 {
		t.Fatalf("listed a session without work: %+v", rows)
	}
	if err := stopped(true).Close(); err != nil {
		t.Fatal(err)
	}
	rows := saved()
	if len(rows) != 1 || rows[0].Reason != "" || !slices.Equal(rows[0].Tasks, []string{"one"}) {
		t.Fatalf("saved work: %+v", rows)
	}
	key := rows[0].Key
	publish := func(ctx context.Context) error {
		t.Helper()
		g, err := OpenSavedSession(t.Context(), cfg, rt, host, key)
		if err != nil {
			t.Fatal(err)
		}
		defer g.Close()
		return g.PublishSession(ctx)
	}
	cut, stop := context.WithCancel(t.Context())
	stop()
	if err := publish(cut); err == nil {
		t.Fatal("published without a context")
	}
	if rows := saved(); len(rows) != 1 || rows[0].Reason != "" || len(rows[0].Tasks) != 1 {
		t.Fatalf("after a cut off attempt: %+v", rows)
	}
	if err := publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rows := saved(); len(rows) != 0 || localFixtureGit(t, host, "show", "HEAD:source") != "done" {
		t.Fatalf("not landed: %+v", rows)
	}
}
