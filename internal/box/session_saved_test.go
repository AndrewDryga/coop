package box

import (
	"context"
	"os"
	"slices"
	"strings"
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
	g, err := OpenSavedSession(t.Context(), cfg, rt, host, key)
	if err != nil {
		t.Fatal(err)
	}
	if !g.MatchesSavedWork(rows[0]) {
		t.Error("rejected unchanged generation")
	}
	if err := g.draft.write(); err != nil {
		t.Fatal(err)
	}
	if g.MatchesSavedWork(rows[0]) {
		t.Error("accepted a different generation of the same checkout")
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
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

// The agent that gets a saved session's commits works under the present
// rules, so it must not see what the project hides by now.
func TestSavedPatchLeavesOutHiddenFiles(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	ctx, host := t.Context(), spec.Repo
	putHostFile(t, host, "docs/plan", "start", 0644)
	localFixtureGit(t, host, "add", "docs/plan")
	localFixtureGit(t, host, "commit", "-qm", "plan", "--only", "docs/plan", "source")
	e, err := OpenEditorCheckout(cfg, rt, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	work, key := e.Workspace(), e.Key()
	g, err := e.Stop(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	putHostFile(t, work, "docs/plan", "private words", 0644)
	putHostFile(t, work, "source", "mine", 0644)
	localFixtureGit(t, work, "commit", "-qm", "work", "--only", "docs/plan", "source")
	putHostFile(t, host, "source", "theirs", 0644)
	localFixtureGit(t, host, "commit", "-qm", "theirs", "--only", "source")
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if patch, err := SavedSessionPatch(ctx, host, key); err != nil || !strings.Contains(string(patch), "+private words") {
		t.Fatalf("shared file: %v\n%s", err, patch)
	}
	putHostFile(t, host, ".coopignore", "docs/plan\n", 0644)
	if patch, err := SavedSessionPatch(ctx, host, key); err == nil || strings.Contains(string(patch), "private words") {
		t.Fatalf("hidden file: %v\n%s", err, patch)
	}

	// After an offer the agent gets the copy without the hidden file, and
	// co:op leaves the rest to the person.
	if err := os.Remove(host + "/.coopignore"); err != nil {
		t.Fatal(err)
	}
	if g, err = OpenSavedSession(ctx, cfg, rt, host, key); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, host, ".coopignore", "docs/plan\n", 0644)
	g.ChangeSharing()
	if err := g.PublishSession(ctx); err == nil {
		t.Fatal("published over a conflict")
	}
	if err := g.OfferCommits(ctx); err != nil {
		t.Fatal(err)
	}
	offer := g.SharingResult().Offer
	if err := g.Close(); err != nil || offer == nil {
		t.Fatalf("offer %+v: %v", offer, err)
	}
	patch, err := SavedSessionPatch(ctx, host, key)
	if err != nil || strings.Contains(string(patch), "private words") || !strings.Contains(string(patch), "+mine") {
		t.Fatalf("offered copy: %v\n%s", err, patch)
	}
	if rows, err := SavedWorks(ctx, host); err != nil || len(rows) != 1 || !rows[0].Offered || rows[0].Reason == "" {
		t.Fatalf("saved work: %+v %v", rows, err)
	}
	localFixtureGit(t, host, "update-ref", "HEAD", offer.Tip)
	if rows, err := SavedWorks(ctx, host); err != nil || len(rows) != 0 {
		t.Fatalf("still listed after the person took them: %+v %v", rows, err)
	}
}
