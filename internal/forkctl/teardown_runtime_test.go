package forkctl

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// forkWithServices makes a project whose committed compose file every fork inherits, plus a fork
// of it, and puts a recording "stubruntime" on PATH. It returns the repo and the record path.
func forkWithServices(t *testing.T, name string) (string, string) {
	t.Helper()
	return forkWithCompose(t, name, "services:\n  db:\n    image: postgres:18.4-alpine\n", "")
}

// forkWithCompose is forkWithServices for a given compose file. answers are shell case arms matched
// against the stub's arguments, for a runtime that has something to list or that fails.
func forkWithCompose(t *testing.T, name, content, answers string) (string, string) {
	t.Helper()
	stubDir := t.TempDir()
	record := filepath.Join(stubDir, "invocations")
	stub := "#!/bin/sh\nprintf '%s\\n' \"$*\" >>" + record + "\ncase \"$*\" in\n" + answers + "esac\n"
	if err := os.WriteFile(filepath.Join(stubDir, "stubruntime"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	repo := initRepo(t)
	compose := filepath.Join(repo, filepath.FromSlash(project.DefaultCompose))
	if err := os.MkdirAll(filepath.Dir(compose), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(compose, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", project.DefaultCompose)
	git(t, repo, "commit", "-qm", "services")
	if _, err := forkspace.Setup(repo, name); err != nil {
		t.Fatal(err)
	}
	return repo, record
}

func stubRuntimeHost() Host {
	return Host{EnsureRuntime: func() (runtime.Runtime, error) { return runtime.Runtime{Name: "stubruntime"}, nil }}
}

func requireServicesDown(t *testing.T, record string) {
	t.Helper()
	got, err := os.ReadFile(record)
	if err != nil || !strings.Contains(string(got), "down") {
		t.Fatalf("the fork's services were never stopped (record %q, %v)", got, err)
	}
}

// Fork commands start with no runtime, so a removal that never detected one read the zero runtime
// as "nothing to stop", deleted the compose file, and left the fork's services running.
func TestForkRmDetectsRuntimeAndStopsServices(t *testing.T) {
	repo, record := forkWithServices(t, "svc")
	c := New(&config.Config{RepoOverride: repo}, runtime.Runtime{}, stubRuntimeHost())
	if code, err := c.ForkRm([]string{"svc", "--yes"}); code != 0 || err != nil {
		t.Fatalf("fork rm = (%d, %v)", code, err)
	}
	requireServicesDown(t, record)
	if pathExists(forkspace.Workspace(repo, "svc")) {
		t.Fatal("workspace was not removed")
	}
}

func TestForkMergeWithoutGateStopsServicesOfDeletedFork(t *testing.T) {
	repo, record := forkWithServices(t, "svc")
	c := New(&config.Config{RepoOverride: repo}, runtime.Runtime{}, stubRuntimeHost())
	if code, err := c.ForkMerge([]string{"svc", "--yes"}); code != 0 || err != nil {
		t.Fatalf("fork merge = (%d, %v)", code, err)
	}
	requireServicesDown(t, record)
	if pathExists(forkspace.Workspace(repo, "svc")) {
		t.Fatal("workspace was not removed")
	}
}

// A runtime that is configured but does not answer may still be running the fork's services, so
// the fork stays, as after any failed teardown, unless the person forces it.
func TestForkRmKeepsForkWhenRuntimeIsUnreachable(t *testing.T) {
	repo, _ := forkWithServices(t, "svc")
	host := Host{EnsureRuntime: func() (runtime.Runtime, error) { return runtime.Runtime{}, errors.New("daemon down") }}
	c := New(&config.Config{RepoOverride: repo, RuntimeName: "stubruntime"}, runtime.Runtime{}, host)
	code, err := c.ForkRm([]string{"svc", "--yes"})
	if code != 1 || err == nil || !strings.Contains(err.Error(), "daemon down") || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("fork rm = (%d, %v), want a kept fork naming the runtime error and --force", code, err)
	}
	if !pathExists(forkspace.Workspace(repo, "svc")) {
		t.Fatal("fork was deleted although its services may still run")
	}
	if code, err := c.ForkRm([]string{"svc", "--yes", "--force"}); code != 0 || err != nil {
		t.Fatalf("fork rm --force = (%d, %v)", code, err)
	}
	if pathExists(forkspace.Workspace(repo, "svc")) {
		t.Fatal("forced removal kept the workspace")
	}
}

// A Compose stop that fails for a file Coop accepts keeps the fork as it is. Removing by label is
// for a file Compose may not run, not a second try after any failure: the label path does not run
// the file's own stop, and a person who wants it has coop down and --force.
func TestForkRmDoesNotStopByLabelWhenAnAcceptedComposeStopFails(t *testing.T) {
	repo, record := forkWithCompose(t, "svc", "services:\n  db:\n    image: postgres:18.4-alpine\n",
		"  compose*\" down\"*) exit 1 ;;\n  \"ps -q -a --filter label=\"*) echo 0f1e2d3c4b5a ;;\n")
	c := New(&config.Config{RepoOverride: repo}, runtime.Runtime{}, stubRuntimeHost())
	code, err := c.ForkRm([]string{"svc", "--yes"})
	if code != 1 || err == nil || !strings.Contains(err.Error(), "was kept") {
		t.Fatalf("fork rm = (%d, %v), want a kept fork", code, err)
	}
	got, _ := os.ReadFile(record)
	if !strings.Contains(string(got), " down") {
		t.Fatalf("the stub never saw the Compose stop, so this test proves nothing:\n%s", got)
	}
	if strings.Contains(string(got), "rm -f 0f1e2d3c4b5a") {
		t.Errorf("fork rm removed containers by label after an accepted file's stop failed:\n%s", got)
	}
	if !pathExists(forkspace.Workspace(repo, "svc")) {
		t.Fatal("fork was deleted although its services may still run")
	}
}

// A Compose file that validation refuses cannot run `compose down`, and the fork's containers are
// still there. Removal stops them by their project label, as coop down does, and runs nothing from
// the file. A stop that fails still keeps the fork, unless the person forces it.
func TestForkRemovalStopsServicesByLabelWhenComposeFileIsRefused(t *testing.T) {
	const refused = "services:\n  db:\n    image: postgres:18.4-alpine\n    privileged: true\n"
	const listing = "  \"ps -q -a --filter label=com.docker.compose.project=\"*) echo 0f1e2d3c4b5a ;;\n" +
		"  \"volume ls --filter\"*) echo svc_pgdata ;;\n"

	t.Run("stops and removes", func(t *testing.T) {
		repo, record := forkWithCompose(t, "svc", refused, listing)
		ws := forkspace.Workspace(repo, "svc")
		byLabel := "ps -q -a --filter label=com.docker.compose.project=" + box.ComposeProject(ws) + "\nrm -f 0f1e2d3c4b5a\n"
		c := New(&config.Config{RepoOverride: repo}, runtime.Runtime{}, stubRuntimeHost())
		if code, err := c.ForkRm([]string{"svc", "--yes"}); code != 0 || err != nil {
			t.Fatalf("fork rm = (%d, %v), want the fork removed", code, err)
		}
		got, _ := os.ReadFile(record)
		calls := string(got)
		if !strings.Contains(calls, byLabel) {
			t.Errorf("the fork's containers were not removed by their label:\n%s", calls)
		}
		if !strings.Contains(calls, "volume rm svc_pgdata\n") {
			t.Errorf("a disposable fork's volumes were left behind:\n%s", calls)
		}
		if strings.HasPrefix(calls, "compose ") || strings.Contains(calls, "\ncompose ") {
			t.Errorf("fork rm ran Compose with the file it refused:\n%s", calls)
		}
		if pathExists(ws) {
			t.Error("workspace was not removed")
		}
	})

	t.Run("merge stops them too", func(t *testing.T) {
		repo, record := forkWithCompose(t, "svc", refused, listing)
		c := New(&config.Config{RepoOverride: repo}, runtime.Runtime{}, stubRuntimeHost())
		if code, err := c.ForkMerge([]string{"svc", "--yes"}); code != 0 || err != nil {
			t.Fatalf("fork merge = (%d, %v)", code, err)
		}
		if got, _ := os.ReadFile(record); !strings.Contains(string(got), "rm -f 0f1e2d3c4b5a\n") {
			t.Errorf("the merged fork's containers were left running:\n%s", got)
		}
	})

	t.Run("keeps the fork when the stop fails", func(t *testing.T) {
		repo, record := forkWithCompose(t, "svc", refused, "  \"rm -f \"*) exit 1 ;;\n"+listing)
		c := New(&config.Config{RepoOverride: repo}, runtime.Runtime{}, stubRuntimeHost())
		code, err := c.ForkRm([]string{"svc", "--yes"})
		if code != 1 || err == nil || !strings.Contains(err.Error(), "was kept") || !strings.Contains(err.Error(), "--force") {
			t.Fatalf("fork rm = (%d, %v), want a kept fork naming --force", code, err)
		}
		if got, _ := os.ReadFile(record); !strings.Contains(string(got), "rm -f 0f1e2d3c4b5a\n") {
			t.Errorf("the fork was kept without trying to stop its containers:\n%s", got)
		}
		if !pathExists(forkspace.Workspace(repo, "svc")) {
			t.Fatal("fork was deleted although its services may still run")
		}
		if code, err := c.ForkRm([]string{"svc", "--yes", "--force"}); code != 0 || err != nil || pathExists(forkspace.Workspace(repo, "svc")) {
			t.Fatalf("fork rm --force = (%d, %v), want the fork removed", code, err)
		}
	})

	// Unlisted volumes cannot be removed, and deleting the fork would leave them with no owner to
	// find them by. The containers still go.
	t.Run("keeps the fork when its volumes cannot be listed", func(t *testing.T) {
		repo, record := forkWithCompose(t, "svc", refused, "  \"volume ls --filter\"*) exit 1 ;;\n"+listing)
		c := New(&config.Config{RepoOverride: repo}, runtime.Runtime{}, stubRuntimeHost())
		code, err := c.ForkRm([]string{"svc", "--yes"})
		if code != 1 || err == nil || !strings.Contains(err.Error(), "was kept") {
			t.Fatalf("fork rm = (%d, %v), want a kept fork", code, err)
		}
		got, _ := os.ReadFile(record)
		if !strings.Contains(string(got), "rm -f 0f1e2d3c4b5a\n") {
			t.Errorf("the fork's containers were left running:\n%s", got)
		}
		if strings.Contains(string(got), "volume rm ") {
			t.Errorf("fork rm removed volumes it could not list:\n%s", got)
		}
		if !pathExists(forkspace.Workspace(repo, "svc")) {
			t.Fatal("fork was deleted although its volumes were not removed")
		}
	})
}
