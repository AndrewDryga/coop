package box

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
)

func TestSavedCheckouts(t *testing.T) {
	host, _, _, _ := sourcePair(t)
	cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
	spec := RunSpec{Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive, Ctx: t.Context()}
	list := func(n int) []SavedCheckout {
		t.Helper()
		rows, err := SavedCheckouts(host)
		if err != nil || len(rows) != n {
			t.Fatalf("saved checkouts: %+v, %v", rows, err)
		}
		return rows
	}
	list(0)
	g, run, record, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	stage := g.draft.edits.stage.Name()
	putHostFile(t, run.Repo, "proof", "retained", 0644)
	never := func(bool) error { t.Fatal("offered to discard an unavailable checkout"); return nil }
	for _, key := range []string{record.Key, "../", ""} {
		if _, err := DiscardSavedCheckout(host, key, never); err == nil {
			t.Fatal("discard accepted an active or invalid key")
		}
	}
	list(0)
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, host, ".gitignore", "new-policy/\n", 0644)
	row := list(1)[0]
	if row.Key != record.Key || row.Directory == "" || row.CheckRuntime {
		t.Fatalf("unexpected record: %+v", row)
	}
	for _, pending := range []struct{ file, text string }{
		{localJournal, `{"Phase":"prepared"}`},
		{localJournal, `{"Phase":"installed","TaskRequests":[{}]}`},
		{sessionTasksFile, "[{}]"},
		{hostFileSlot("saved"), "host data"},
	} {
		file := filepath.Join(stage, pending.file)
		if err := os.WriteFile(file, []byte(pending.text), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := DiscardSavedCheckout(host, record.Key, never); err == nil {
			t.Fatal("discarded pending changes")
		}
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := DiscardSavedCheckout(host, record.Key, func(bool) error { return os.ErrPermission }); err == nil {
		t.Fatal("cancellation reported success")
	}
	assertSource(t, row.Directory, "proof", "retained")
	if err := os.Rename(run.Repo, run.Repo+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(run.Repo+"-old", run.Repo); err != nil {
		t.Fatal(err)
	}
	list(0)
	if _, err := DiscardSavedCheckout(host, record.Key, never); err == nil {
		t.Fatal("accepted a replaced root")
	}
	if err := os.Remove(run.Repo); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(run.Repo, 0700); err != nil {
		t.Fatal(err)
	}
	list(0)
	if _, err := DiscardSavedCheckout(host, record.Key, never); err == nil {
		t.Fatal("accepted a replaced root")
	}
	if err := os.Remove(run.Repo); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(run.Repo+"-old", run.Repo); err != nil {
		t.Fatal(err)
	}
	list(1)
	if _, err := DiscardSavedCheckout(host, record.Key, func(bool) error { return nil }); err != nil {
		t.Fatal(err)
	}
	list(0)
	if _, err := os.Lstat(run.Repo); !os.IsNotExist(err) {
		t.Fatal("left a discarded checkout behind")
	}
	if _, err := os.Lstat(filepath.Join(host, "proof")); !os.IsNotExist(err) {
		t.Fatal("discovery installed files")
	}
}

func TestSavedCheckoutsAfterInterruption(t *testing.T) {
	host, _, _, _ := sourcePair(t)
	cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
	spec := RunSpec{Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive, Ctx: t.Context()}
	g, _, record, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	g.retain = true // Shutdown could not confirm that the writer stopped.
	owner := [2]string{"docker", "stopped"}
	if err := g.draft.setOwner(owner); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err == nil {
		t.Fatal("expected an unconfirmed shutdown")
	}
	if _, err := DiscardSavedCheckout(host, record.Key, func(bool) error { return nil }); err == nil {
		t.Fatal("discarded a checkout with an unconfirmed writer")
	}
	for range 2 {
		rows, err := SavedCheckouts(host)
		if err != nil || len(rows) != 1 || rows[0].Key != record.Key || !rows[0].CheckRuntime || rows[0].Directory != "" {
			t.Fatalf("unconfirmed writer: %+v, %v", rows, err)
		}
	}
}

// A record is host state, but a damaged one must never reach the commands a
// person copies, also when Git cannot tell which commits still wait.
func TestSavedCheckoutsListOnlyValidOffers(t *testing.T) {
	host, _, _, _ := sourcePair(t)
	head := localFixtureGit(t, host, "rev-parse", "HEAD")
	good := SharedCommits{Base: head, Tip: head, Merges: true}
	saveOffers(t, host, good, SharedCommits{Base: head, Tip: "--exec=touch", Merges: true}, SharedCommits{Base: "$(id)", Tip: head})
	localFixtureGit(t, host, "symbolic-ref", "HEAD", "refs/heads/unborn")
	rows, err := SavedCheckouts(host)
	if err != nil || len(rows) != 1 || !reflect.DeepEqual(rows[0].Offers, []SharedCommits{good}) {
		t.Fatalf("listed %+v %v", rows, err)
	}
}

// The confirmation is asked about exactly the refs that go. A ref a person
// moved, before or while the question waits, stays and is named.
func TestDiscardSavedCheckoutNamesTheCommitsItDeletes(t *testing.T) {
	for scenario, tc := range map[string]struct{ asked, moved bool }{
		"kept": {true, false}, "removed": {false, false}, "moved": {false, true}, "moved meanwhile": {true, true},
	} {
		t.Run(scenario, func(t *testing.T) {
			host, _, _, _ := sourcePair(t)
			other := localFixtureGit(t, host, "rev-parse", "HEAD")
			tip := localFixtureGit(t, host, "commit-tree", "-m", "offered", "-p", other, "HEAD^{tree}")
			key, ref := saveOffers(t, host, SharedCommits{Base: other, Tip: tip}), shareableRefs+tip
			switch scenario {
			case "kept", "moved meanwhile":
				localFixtureGit(t, host, "update-ref", ref, tip)
			case "moved":
				localFixtureGit(t, host, "update-ref", ref, other)
			}
			moved, err := DiscardSavedCheckout(host, key, func(offered bool) error {
				if offered != tc.asked {
					t.Errorf("confirmation says %v", offered)
				}
				if scenario == "moved meanwhile" {
					localFixtureGit(t, host, "update-ref", ref, other)
				}
				return nil
			})
			var want []string
			left := ""
			if tc.moved {
				want, left = []string{ref}, other
			}
			if err != nil || !slices.Equal(moved, want) || localFixtureGit(t, host, "for-each-ref", "--format=%(objectname)", shareableRefs) != left {
				t.Errorf("discarded with %v %v", moved, err)
			}
			if rows, err := SavedCheckouts(host); err != nil || len(rows) != 0 {
				t.Errorf("still saved: %+v %v", rows, err)
			}
		})
	}
}

// saveOffers closes a session whose record names offers, and returns its key.
func saveOffers(t *testing.T, host string, offers ...SharedCommits) string {
	t.Helper()
	cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
	spec := RunSpec{Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive, Ctx: t.Context()}
	g, _, record, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
	if err != nil {
		t.Fatal(err)
	}
	g.draft.record.Offers = offers
	if err := errors.Join(g.draft.write(), g.Close()); err != nil {
		t.Fatal(err)
	}
	return record.Key
}
