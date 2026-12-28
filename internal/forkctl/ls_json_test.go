package forkctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// coop fork ls --json reports the root workspace (even with no forks) and its per-port serve URLs,
// each derived from project.HostPort of the WORKSPACE path — so host tooling discovers URLs without
// reproducing the port hash.
func TestForkLsJSON(t *testing.T) {
	// By its real path: the serve port is keyed by the path Coop names the project by.
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte("serve:\n  ports: [4000]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := &Control{cfg: &config.Config{RepoOverride: repo}}
	out := captureStdout(t, func() {
		if code, err := c.ForkLs([]string{"--json"}); code != 0 || err != nil {
			t.Fatalf("fork ls --json: (%d, %v)", code, err)
		}
	})
	var got struct {
		Workspaces []struct {
			Name  string            `json:"name"`
			Path  string            `json:"path"`
			Serve map[string]string `json:"serve"`
		} `json:"workspaces"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("bad json: %v\n%s", err, out)
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &envelope); err != nil {
		t.Fatal(err)
	}
	if _, present := envelope["problems"]; present {
		t.Fatalf("healthy fork list emitted a null/empty problems field: %s", out)
	}
	if len(got.Workspaces) != 1 || got.Workspaces[0].Name != "root" {
		t.Fatalf("want a single root workspace, got %+v", got.Workspaces)
	}
	want := fmt.Sprintf("http://localhost:%d", project.HostPort(repo, 4000))
	if got.Workspaces[0].Serve["4000"] != want {
		t.Errorf("serve URL for 4000 = %q, want %q", got.Workspaces[0].Serve["4000"], want)
	}
}

// The service URLs of the workspaces are read side by side and stay each workspace's own: the runtime
// answers here only once every workspace has asked it.
func TestForkLsJSONReadsServicesSideBySide(t *testing.T) {
	repo := initRepo(t)
	workspaces := []string{repo}
	for _, name := range []string{"a", "b", "c"} {
		forkFolder(t, repo, name)
		workspaces = append(workspaces, forkspace.Workspace(repo, name))
	}
	for _, ws := range workspaces {
		writeTaskFile(t, filepath.Join(ws, ".agent", "compose.yml"), "services:\n  db:\n    image: example/db\n    expose: [\"5432\"]\n")
	}
	asked := t.TempDir()
	cli := filepath.Join(t.TempDir(), "stubruntime")
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in *"config --format json"*) ;; *) exit 0 ;; esac
: > %[1]q/$$
i=0
while [ "$(ls %[1]q | wc -l)" -lt %[2]d ]; do
  i=$((i+1)); [ $i -lt 100 ] || exit 1
  sleep 0.1
done
echo '{"services":{"db":{"image":"example/db","expose":["5432"]}}}'
`, asked, len(workspaces))
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}, host: Host{EnsureRuntime: func() (runtime.Runtime, error) {
		return runtime.Runtime{Name: cli}, nil
	}}}
	var got struct {
		Workspaces []struct {
			Name     string            `json:"name"`
			Services map[string]string `json:"services"`
		} `json:"workspaces"`
	}
	out := captureStdout(t, func() {
		if code, err := c.ForkLs([]string{"--json"}); code != 0 || err != nil {
			t.Fatalf("fork ls --json: (%d, %v)", code, err)
		}
	})
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("bad json: %v\n%s", err, out)
	}
	if len(got.Workspaces) != len(workspaces) {
		t.Fatalf("workspaces = %+v", got.Workspaces)
	}
	for i, ws := range workspaces {
		want := fmt.Sprintf("://localhost:%d", project.HostPortFor(ws, "db:5432"))
		if url := got.Workspaces[i].Services["db:5432"]; !strings.HasSuffix(url, want) {
			t.Errorf("%s has the service URL %q, want one ending in %s", got.Workspaces[i].Name, url, want)
		}
	}
}

// Outside Git the empty fork list points at Git, not at a fork that cannot be made there; in a
// project it offers the fork.
func TestForkLsEmptyOutsideGitPointsAtGit(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	out := captureStdout(t, func() {
		if code, err := (&Control{cfg: &config.Config{}}).ForkLs(nil); code != 0 || err != nil {
			t.Fatalf("fork ls outside Git: (%d, %v)", code, err)
		}
	})
	if !strings.Contains(out, "Forks need a Git repository: run git init, then coop init.") || strings.Contains(out, "Create one") {
		t.Errorf("fork ls outside Git = %q, want the Git step and no fork suggestion", out)
	}
	out = captureStdout(t, func() {
		if code, err := (&Control{cfg: &config.Config{RepoOverride: dir}}).ForkLs(nil); code != 0 || err != nil {
			t.Fatalf("fork ls in a project: (%d, %v)", code, err)
		}
	})
	if !strings.Contains(out, "Create one: coop fork myfork claude") {
		t.Errorf("fork ls in a project = %q, want the fork suggestion", out)
	}
}

func TestForkLsJSONRejectsInvalidProjectWithoutOutputOrRuntime(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, project.File), []byte("serve:\n  portz: [4000]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runtimeCalls := 0
	c := &Control{
		cfg: &config.Config{RepoOverride: repo},
		host: Host{EnsureRuntime: func() (runtime.Runtime, error) {
			runtimeCalls++
			return runtime.Runtime{}, nil
		}},
	}
	var code int
	var runErr error
	out := captureStdout(t, func() { code, runErr = c.ForkLs([]string{"--json"}) })
	if code != -1 || runErr == nil || !strings.Contains(runErr.Error(), project.File) {
		t.Fatalf("fork ls --json = (%d, %v), want policy error", code, runErr)
	}
	if out != "" {
		t.Fatalf("invalid project emitted partial JSON: %q", out)
	}
	if runtimeCalls != 0 {
		t.Fatalf("invalid project resolved runtime %d time(s)", runtimeCalls)
	}
}

func TestForkLsJSONRejectsBrokenForkRootWithoutOutput(t *testing.T) {
	repo := t.TempDir()
	if err := os.WriteFile(forkspace.Home(repo), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := &Control{cfg: &config.Config{RepoOverride: repo}}
	var code int
	var runErr error
	out := captureStdout(t, func() { code, runErr = c.ForkLs([]string{"--json"}) })
	if code != -1 || runErr == nil || !strings.Contains(runErr.Error(), forkspace.Home(repo)) {
		t.Fatalf("fork ls --json = (%d, %v), want fork discovery error", code, runErr)
	}
	if out != "" {
		t.Fatalf("broken fork discovery emitted partial JSON: %q", out)
	}
}

func TestForkLsJSONIncludesLiveSandboxCounts(t *testing.T) {
	repo := t.TempDir()
	workspace := forkspace.Workspace(repo, "active")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(repo, "active")
	if err != nil {
		t.Fatal(err)
	}
	identity, err := forkspace.EnsureGenerationLocked(repo, "active")
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	execution, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{
		Kind: forkspace.ExecutionForkACP, Role: forkspace.ExecutionRoleActive,
		Workspace: workspace, Fork: &identity, SourceID: "live-sandbox",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = forkspace.EndExecution(repo, execution) })
	c := &Control{cfg: &config.Config{RepoOverride: repo}}
	out := captureStdout(t, func() {
		if code, err := c.ForkLs([]string{"--json"}); code != 0 || err != nil {
			t.Fatalf("fork ls --json: (%d, %v)", code, err)
		}
	})
	var got struct {
		Workspaces []struct {
			Name   string `json:"name"`
			Status *struct {
				State           string `json:"state"`
				ActiveSandboxes int    `json:"active_sandboxes"`
			} `json:"status"`
		} `json:"workspaces"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Workspaces) != 2 || got.Workspaces[1].Name != "active" || got.Workspaces[1].Status == nil ||
		got.Workspaces[1].Status.State != "active" || got.Workspaces[1].Status.ActiveSandboxes != 1 {
		t.Fatalf("active fork JSON status = %+v", got.Workspaces)
	}
}

func TestForkLsJSONIncludesForkStatus(t *testing.T) {
	repo := t.TempDir()
	workspace := forkspace.Workspace(repo, "perf")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	// A file makes the folder a fork: one that holds only empty folders counts as gone.
	if err := os.WriteFile(filepath.Join(workspace, "README.md"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := &Control{cfg: &config.Config{RepoOverride: repo}}
	out := captureStdout(t, func() {
		if code, err := c.ForkLs([]string{"--json"}); code != 0 || err != nil {
			t.Fatalf("fork ls --json: (%d, %v)", code, err)
		}
	})
	var got struct {
		Workspaces []struct {
			Name   string `json:"name"`
			Status *struct {
				State string `json:"state"`
			} `json:"status"`
		} `json:"workspaces"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Workspaces) != 2 || got.Workspaces[1].Name != "perf" || got.Workspaces[1].Status == nil ||
		got.Workspaces[1].Status.State != "idle" {
		t.Fatalf("fork JSON status = %+v", got.Workspaces)
	}
}

// A cost that was not counted is a problem the listing states, not a cost line that silently goes.
func TestForkLsStatesACostThatWasNotCounted(t *testing.T) {
	repo := t.TempDir()
	workspace := forkspace.Workspace(repo, "busy")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "README.md"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := &Control{cfg: &config.Config{RepoOverride: repo}, host: Host{ForkCost: func(string) (float64, string, error) {
		return 0, "", errors.New("more than 4096 files in .agent/runs, not counted")
	}}}
	out := captureStdout(t, func() {
		if code, err := c.ForkLs([]string{"--json"}); code != 0 || err != nil {
			t.Fatalf("fork ls --json: (%d, %v)", code, err)
		}
	})
	var got struct {
		Problems []string `json:"problems"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got.Problems, "fork busy: cost: more than 4096 files in .agent/runs, not counted") {
		t.Fatalf("problems = %q, want the uncounted cost", got.Problems)
	}
	if line := c.host.costLine(workspace); line != "more than 4096 files in .agent/runs, not counted" {
		t.Fatalf("review cost line = %q, want the reason", line)
	}
}

// Every fact the listing prints for a fork is in its JSON status as a value: a tool reads the agent,
// branch, size of the change, uncommitted work and last activity without parsing the listing.
func TestForkLsJSONCarriesTheListingsFacts(t *testing.T) {
	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "facts")
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(repo, "facts")
	if err != nil {
		t.Fatal(err)
	}
	_, err = forkspace.EnsureGenerationLocked(repo, "facts")
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveForkAgent(ws, "codex"); err != nil {
		t.Fatal(err)
	}
	if err := SaveForkTarget(ws, "codex:gpt-6/high@work"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "new.txt"), []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, ws, "add", "new.txt")
	git(t, ws, "commit", "-qm", "add new.txt")
	if err := os.WriteFile(filepath.Join(ws, "scratch.txt"), []byte("not committed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := &Control{cfg: &config.Config{RepoOverride: repo}}
	text, _, raw := listForkStatus(t, c, "facts")
	var status struct {
		Agent       string     `json:"agent"`
		Branch      string     `json:"branch"`
		Insertions  int        `json:"insertions"`
		Deletions   int        `json:"deletions"`
		Uncommitted bool       `json:"uncommitted"`
		UpdatedAt   *time.Time `json:"updated_at"`
		Phases      *struct {
			InProgress int `json:"in_progress"`
			Reviewing  int `json:"reviewing"`
			Ready      int `json:"ready"`
			Blocked    int `json:"blocked"`
		} `json:"phases"`
	}
	if err := json.Unmarshal([]byte(raw), &status); err != nil {
		t.Fatalf("bad status json: %v\n%s", err, raw)
	}
	if !strings.Contains(text, "Agent: "+status.Agent) || status.Agent != "codex:gpt-6/high@work" {
		t.Errorf("agent = %q, want the saved target the listing shows:\n%s", status.Agent, text)
	}
	if !strings.Contains(text, "Branch: "+status.Branch) || status.Branch == "" {
		t.Errorf("branch = %q, want the one the listing shows:\n%s", status.Branch, text)
	}
	if status.Insertions != 2 || status.Deletions != 0 || !status.Uncommitted || !strings.Contains(text, "Changes: +2 −0 · uncommitted changes") {
		t.Errorf("changes = +%d −%d uncommitted=%v, want +2 −0 with uncommitted work as listed:\n%s", status.Insertions, status.Deletions, status.Uncommitted, text)
	}
	if status.UpdatedAt == nil || time.Since(*status.UpdatedAt) > time.Minute || status.UpdatedAt.Location() != time.UTC {
		t.Errorf("updated_at = %v, want a UTC time within the last minute", status.UpdatedAt)
	}
	if status.Phases == nil {
		t.Errorf("phases missing from %s", raw)
	}
	if strings.Contains(raw, `"reported_cost_usd"`) || strings.Contains(raw, `"start_error"`) || strings.Contains(raw, `"last_loop"`) {
		t.Errorf("a fact nobody recorded is present: %s", raw)
	}
}

// coop fork ls --json lists each approved uses: dependency's variables on every workspace.
func TestForkLsJSONListsUses(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte("uses:\n  api:\n    repo: github.com/acme/api\n    env: {API_URL: api}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := box.SetUsesOverride(repo, "api", "", "https://api.example.com"); err != nil {
		t.Fatal(err)
	}
	listing := func() string {
		return captureStdout(t, func() {
			if code, err := (&Control{cfg: &config.Config{RepoOverride: repo}}).ForkLs([]string{"--json"}); code != 0 || err != nil {
				t.Fatalf("fork ls --json: (%d, %v)", code, err)
			}
		})
	}
	if out := listing(); strings.Contains(out, `"uses"`) || !strings.Contains(out, "uses: not approved; run coop approve") {
		t.Fatalf("unapproved uses listed: %s", out)
	}
	p, err := project.Load(repo)
	if err != nil {
		t.Fatal(err)
	}
	review, err := box.ReviewUses(context.Background(), repo, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := review.Approve(); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Workspaces []struct {
			Uses map[string]map[string]string `json:"uses"`
		} `json:"workspaces"`
	}
	if err := json.Unmarshal([]byte(listing()), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Workspaces) != 1 || got.Workspaces[0].Uses["api"]["API_URL"] != "https://api.example.com" {
		t.Errorf("uses = %+v", got.Workspaces)
	}
}
