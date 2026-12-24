package loop

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func TestRebaseCheckAttempts(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	host, git := gitrepo.New(t)
	host, err := filepath.EvalSymlinks(host)
	if err != nil {
		t.Fatal(err)
	}
	write := func(dir, file, contents string) {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(contents), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write(host, ".env", "private")
	write(host, "source", "original")
	git("add", ".")
	git("commit", "-qm", "base")
	ws, err := forkspace.Setup(host, "beta")
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(host, "beta")
	if err != nil {
		t.Fatal(err)
	}
	id, err := forkspace.EnsureGenerationLocked(host, "beta")
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	c := &Control{cfg: &config.Config{ConfigDir: t.TempDir()}}
	spec := box.RunSpec{Ctx: t.Context(), Repo: ws, ActivityRepo: host, ActivityKind: forkspace.ExecutionForkLoop, ForkName: id.Name, ForkGeneration: string(id.Generation), ForkOwner: "test", Batch: true, Quiet: true}
	check := RebaseSpec{CheckOnly: true, Branch: "beta", CheckHead: forkspace.GitOut(ws, "rev-parse", "HEAD")}
	for _, kind := range []string{"failed", "passed", "tracked", "withheld", "outside"} {
		var scratch string
		c.boxRun = func(attempt box.RunSpec) (int, error) {
			scratch = attempt.Repo
			if scratch == ws || scratch == host || attempt.Workdir != ws {
				t.Fatal("wrong working tree")
			}
			for _, rel := range []string{".env", "generated"} {
				if _, err := os.Lstat(filepath.Join(scratch, rel)); !os.IsNotExist(err) {
					t.Fatalf("%s present at launch %v", rel, err)
				}
			}
			write(scratch, "generated", "ok")
			switch kind {
			case "failed":
				write(scratch, "source", "failed")
				return 1, nil
			case "tracked":
				write(scratch, "source", "changed")
			case "withheld":
				write(scratch, ".env", "replacement")
			case "outside":
				write(ws, "source", "manual")
			}
			return 0, nil
		}
		code, err := c.runRebaseCheck(spec, check)
		if scratch == "" {
			t.Fatalf("%s: check never ran: %v", kind, err)
		}
		switch kind {
		case "failed":
			if code != 1 || err != nil {
				t.Fatalf("lost retry: %d %v", code, err)
			}
		case "passed":
			if code != 0 || err != nil {
				t.Fatalf("good result rejected: %d %v", code, err)
			}
		default:
			if code == 0 || !errors.As(err, new(*box.LaunchRefused)) {
				t.Fatalf("accepted %s: %d %v", kind, code, err)
			}
		}
		if _, err := os.Lstat(scratch); !os.IsNotExist(err) {
			t.Fatalf("checkout left behind: %v", err)
		}
		want := "original"
		if kind == "outside" {
			want = "manual"
		}
		if got, err := os.ReadFile(filepath.Join(ws, "source")); err != nil || string(got) != want {
			t.Fatalf("lost fork file %q %v", got, err)
		}
	}
}
