package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A commit is signed when its header carries a signature, as coop sign decides; a message line
// that looks like one does not count.
func TestParseRawLog(t *testing.T) {
	raw := "commit 1111111111111111111111111111111111111111\ntree t\nauthor A <a@a> 1765300000 +0000\ncommitter A <a@a> 1765300000 +0000\ngpgsig -----BEGIN SSH SIGNATURE-----\n AAAA\n -----END SSH SIGNATURE-----\n\n    Signed one\n\n    body\n" +
		"commit 2222222222222222222222222222222222222222\ntree t\nauthor A <a@a> 1765300100 +0000\ncommitter A <a@a> 1765300100 +0000\n\n    Not signed\n    gpgsig in the message\n"
	got := parseRawLog(raw)
	if len(got) != 2 || !got[0].Signed || got[0].Subject != "Signed one" || got[1].Signed || got[1].Subject != "Not signed" ||
		got[1].CommittedAt != time.Unix(1765300100, 0).UTC() {
		t.Fatalf("parsed = %+v", got)
	}
}

// coop status --json reads the whole project in one document: tasks, forks, the branch with what
// its upstream lacks, the network, the checks command and the accounts.
func TestStatusJSON(t *testing.T) {
	repo := initRepo(t)
	upstream := filepath.Join(t.TempDir(), "up.git")
	git(t, repo, "init", "-q", "--bare", upstream)
	git(t, repo, "remote", "add", "origin", upstream)
	git(t, repo, "push", "-q", "-u", "origin", "main")
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "b.txt")
	git(t, repo, "commit", "-qm", "Add b")
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte("gate: make check\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	a := &app{cfg: freshConfig(t)}
	a.cfg.RepoOverride = repo
	var code int
	var err error
	out := captureStdout(t, func() { code, err = a.cmdStatus([]string{"--json"}) })
	var got struct {
		Version int    `json:"version"`
		Project string `json:"project"`
		Forks   []any  `json:"forks"`
		Runs    []any  `json:"runs"`
		Branch  struct {
			Name, Upstream string
			Ahead          []struct {
				Subject string `json:"subject"`
				Signed  bool   `json:"signed"`
			} `json:"ahead"`
		} `json:"branch"`
		Network *struct {
			Mode string `json:"mode"`
		} `json:"network"`
		Checks struct {
			Configured bool   `json:"configured"`
			Command    string `json:"command"`
		} `json:"checks"`
		Accounts struct {
			Agents []any `json:"agents"`
		} `json:"accounts"`
	}
	if code != 0 || err != nil || json.Unmarshal([]byte(out), &got) != nil {
		t.Fatalf("status --json = (%d, %v)\n%s", code, err, out)
	}
	if resolved, _ := filepath.EvalSymlinks(repo); got.Version != 1 || got.Project != resolved || len(got.Forks) != 1 || got.Runs == nil {
		t.Errorf("header = %+v", got)
	}
	if got.Branch.Name != "main" || got.Branch.Upstream != "origin/main" || len(got.Branch.Ahead) != 1 || got.Branch.Ahead[0].Subject != "Add b" || got.Branch.Ahead[0].Signed {
		t.Errorf("branch = %+v", got.Branch)
	}
	if got.Network == nil || got.Network.Mode == "" || !got.Checks.Configured || got.Checks.Command != "make check" || len(got.Accounts.Agents) == 0 {
		t.Errorf("network %+v, checks %+v, accounts %d", got.Network, got.Checks, len(got.Accounts.Agents))
	}
	if code, err := a.cmdStatus(nil); code != 2 || err == nil || !strings.Contains(err.Error(), "--json") {
		t.Errorf("status without --json = (%d, %v), want a usage error naming --json", code, err)
	}
}

// --watch prints the document once, then only when it changes.
func TestStatusWatchPrintsOnChange(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	a := &app{cfg: freshConfig(t)}
	a.cfg.RepoOverride = repo
	ctx, cancel := context.WithCancel(context.Background())
	out := captureStdout(t, func() {
		go func() {
			time.Sleep(300 * time.Millisecond)
			// The project's checks command is part of the document.
			_ = os.MkdirAll(filepath.Join(repo, ".agent"), 0o755)
			_ = os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte("gate: make check\n"), 0o644)
			time.Sleep(300 * time.Millisecond)
			cancel()
		}()
		if code, err := a.watchStatus(ctx, func() []string { return []string{repo} }, 50*time.Millisecond); code != 0 || err != nil {
			t.Errorf("watch = (%d, %v)", code, err)
		}
	})
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 {
		t.Fatalf("watch printed %d lines over a change, want the first and one after the change:\n%s", len(lines), out)
	}
	for _, line := range lines {
		var doc map[string]any
		if err := json.Unmarshal([]byte(line), &doc); err != nil || doc["version"] != float64(1) {
			t.Errorf("a line is not one status document: %v\n%s", err, line)
		}
	}
}

// An approval changes no file in the project but its marker, and a program waiting on the network
// review must see it at the next tick, not at the next timed reread.
func TestStatusWatchPrintsOnApproval(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	yaml := "box:\n  egress: filtered\n  egress_rules:\n    - to: {domain: example.com}\n      protocol: tls\n      ports: [443]\n"
	if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	store := openForkApprovalSnapshotStore(t)
	a := &app{cfg: freshConfig(t)}
	a.cfg.RepoOverride = repo
	ctx, cancel := context.WithCancel(context.Background())
	out := captureStdout(t, func() {
		go func() {
			time.Sleep(300 * time.Millisecond)
			approveForkApprovalSnapshotProject(t, store, repo)
			time.Sleep(300 * time.Millisecond)
			cancel()
		}()
		if code, err := a.watchStatus(ctx, func() []string { return []string{repo} }, 50*time.Millisecond); code != 0 || err != nil {
			t.Errorf("watch = (%d, %v)", code, err)
		}
	})
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 {
		t.Fatalf("watch printed %d lines over an approval, want the first and one after it:\n%s", len(lines), out)
	}
	if !strings.Contains(lines[0], `"pending"`) || strings.Contains(lines[1], `"pending"`) {
		t.Errorf("the approval did not clear the pending review:\n%s", out)
	}
}

// A push replaces refs/remotes/<remote>/<branch>. The watch must see it, also for a branch
// whose name has a slash.
func TestStatusStampSeesAPushedBranch(t *testing.T) {
	repo, gitDir := t.TempDir(), t.TempDir()
	for _, ref := range []string{"refs/remotes/origin/main", "refs/remotes/origin/chore/bump"} {
		path := filepath.Join(gitDir, ref)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, ref := range []string{"refs/remotes/origin/main", "refs/remotes/origin/chore/bump"} {
		before := statusStamp(repo, nil, gitDir)
		// git writes <ref>.lock and renames it over the ref, which moves the folder's time.
		dir := filepath.Dir(filepath.Join(gitDir, ref))
		later := time.Now().Add(time.Hour)
		if err := os.Chtimes(dir, later, later); err != nil {
			t.Fatal(err)
		}
		if statusStamp(repo, nil, gitDir) == before {
			t.Errorf("the stamp did not change when %s was replaced", ref)
		}
	}
}
