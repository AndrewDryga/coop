package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
)

func TestParseForkCreateIsolatedIsOptIn(t *testing.T) {
	for _, args := range [][]string{{"safe", "codex", "--isolated"}, {"safe", "frontier", "--isolated", "-d"}, {"safe", "--isolated"}} {
		parsed, err := parseForkCreate(args)
		if err != nil || !parsed.isolated {
			t.Fatalf("parse %v = %+v, %v", args, parsed, err)
		}
	}
	parsed, err := parseForkCreate([]string{"ordinary", "codex"})
	if err != nil || parsed.isolated {
		t.Fatalf("default boundary changed: %+v, %v", parsed, err)
	}
}

func TestIsolatedForkRefusesExistingOrdinaryBeforeLaunch(t *testing.T) {
	repo := initRepo(t)
	ws, err := forkspace.Setup(repo, "ordinary")
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(ws, ".git", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: &config.Config{RepoOverride: repo}}
	code, err := a.forkCreate([]string{"ordinary", "codex", "--isolated"})
	if code != 1 || err == nil || !strings.Contains(err.Error(), "existing work is unchanged") {
		t.Fatalf("ordinary upgrade = %d, %v", code, err)
	}
	after, err := os.ReadFile(filepath.Join(ws, ".git", "HEAD"))
	if err != nil || string(before) != string(after) {
		t.Fatalf("refusal changed fork HEAD: %q -> %q, %v", before, after, err)
	}
}

func TestRecoverForkBoundaryKeepsIsolatedAdmission(t *testing.T) {
	repo := initRepo(t)
	if err := setupForkBoundary(nil, repo, "safe", true); err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(repo, "safe")
	if err != nil {
		t.Fatal(err)
	}
	identity, err := bindForkBoundary(repo, "safe", true)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(forkspace.GenerationPath(repo, "safe")); err != nil {
		t.Fatal(err)
	}
	recovered, present, err := recoverForkBoundary(repo, "safe")
	if err != nil || !present || recovered != identity {
		t.Fatalf("recover = %+v, %v, %v", recovered, present, err)
	}
	if isolated, err := forkspace.IsolatedGeneration(repo, recovered); err != nil || !isolated {
		t.Fatalf("recovery downgraded fresh/reopen boundary: %v, %v", isolated, err)
	}
}

func TestIsolatedModeSurvivesMissingWorkspaceBeforeRecreation(t *testing.T) {
	repo := initRepo(t)
	if err := setupForkBoundary(nil, repo, "safe", true); err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(repo, "safe")
	if err != nil {
		t.Fatal(err)
	}
	_, err = bindForkBoundary(repo, "safe", true)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(forkspace.Workspace(repo, "safe")); err != nil {
		t.Fatal(err)
	}
	for _, fresh := range []bool{false, true} {
		isolated, err := forkBoundaryMode(repo, "safe", false, fresh)
		if err != nil || !isolated {
			t.Fatalf("missing workspace fresh=%v downgraded recreation: %v, %v", fresh, isolated, err)
		}
	}
}

func TestNativeForkDoesNotAdoptUnreservedImmutablePrimary(t *testing.T) {
	repo := initRepo(t)
	workspace := forkspace.Workspace(repo, "interrupted-primary")
	if err := os.MkdirAll(filepath.Join(workspace, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, ".git", forkspace.ImmutablePrimaryMarker), []byte(`{"version":99}`), 0600); err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(repo, "interrupted-primary")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := forkBoundaryMode(repo, "interrupted-primary", false, false); err == nil {
		t.Fatal("native fork recovered unfinished controller projection")
	}
	if _, err := bindForkBoundary(repo, "interrupted-primary", false); err == nil {
		t.Fatal("native fork adopted unfinished controller projection")
	}
	if _, present, err := forkspace.ReadGeneration(repo, "interrupted-primary"); err != nil || present {
		t.Fatalf("native refusal still created generation: %t %v", present, err)
	}
}

func TestForkOfABranchWithNoCommitsSaysSo(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	for _, isolated := range []bool{false, true} {
		repo := t.TempDir()
		if out, err := exec.Command("git", "-C", repo, "init", "-q", "-b", "trunk").CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, out)
		}
		err := setupForkBoundary(nil, repo, "api", isolated)
		if err == nil || !strings.Contains(err.Error(), "Your branch trunk has no commits yet") || !strings.Contains(err.Error(), "git commit") {
			t.Fatalf("isolated=%v: %v", isolated, err)
		}
		if _, err := os.Stat(forkspace.Workspace(repo, "api")); !os.IsNotExist(err) {
			t.Fatalf("a refused fork left its folder: %v", err)
		}
	}
}
