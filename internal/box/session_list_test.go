package box

import (
	"os"
	"path/filepath"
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
	putHostFile(t, run.Repo, "proof", "retained", 0644)
	list(0)
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, host, ".gitignore", "new-policy/\n", 0644)
	row := list(1)[0]
	if row.Key != record.Key || row.Directory == "" || row.CheckRuntime {
		t.Fatalf("unexpected record: %+v", row)
	}
	assertSource(t, row.Directory, "proof", "retained")
	if err := os.Rename(run.Repo, run.Repo+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(run.Repo+"-old", run.Repo); err != nil {
		t.Fatal(err)
	}
	list(0)
	if err := os.Remove(run.Repo); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(run.Repo, 0700); err != nil {
		t.Fatal(err)
	}
	list(0)
	if err := os.Remove(run.Repo); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(run.Repo+"-old", run.Repo); err != nil {
		t.Fatal(err)
	}
	list(1)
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
	for range 2 {
		rows, err := SavedCheckouts(host)
		if err != nil || len(rows) != 1 || rows[0].Key != record.Key || !rows[0].CheckRuntime || rows[0].Directory != "" {
			t.Fatalf("unconfirmed writer: %+v, %v", rows, err)
		}
	}
}
