package forkspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A Compose project's start lock is its own: two starts of one project take turns, a start of another
// project in the same workspace does not wait, and neither waits for the workspace's launch lock, which
// every running box holds shared. A name that could leave the lock folder is refused.
func TestServiceStartLocksAreOnePerComposeProject(t *testing.T) {
	t.Setenv(TestExecutionRegistryRootEnv, t.TempDir())
	repo := t.TempDir()
	box, err := LockServiceLaunch(t.Context(), repo, false)
	if err != nil {
		t.Fatal(err)
	}
	defer box()
	first, err := LockServiceStart(t.Context(), repo, "coop-repo-12345678", true)
	if err != nil {
		t.Fatalf("a start waited for a running box: %v", err)
	}
	brief, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, err := LockServiceStart(brief, repo, "coop-repo-12345678", true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a second start of the same project = %v, want it to wait", err)
	}
	other, err := LockServiceStart(t.Context(), repo, "coop-repo-12345678-run-87654321", true)
	if err != nil {
		t.Fatalf("another project's start waited: %v", err)
	}
	other()
	first()
	again, err := LockServiceStart(t.Context(), repo, "coop-repo-12345678", true)
	if err != nil {
		t.Fatal(err)
	}
	again()
	for _, name := range []string{"", ".", "..", "../x", "a/b", "a\x00b"} {
		if _, err := LockServiceStart(t.Context(), repo, name, true); err == nil {
			t.Errorf("project %q was accepted", name)
		}
	}
}

// Every session has a Compose project of its own, so its start lock goes once nobody holds it and it
// is a day old, even while the repository lives: the next start of that project makes it again. A
// held one, and a fresh one, stay.
func TestServiceLaunchLockSweepRemovesOldStartLocks(t *testing.T) {
	t.Setenv(TestExecutionRegistryRootEnv, t.TempDir())
	repo := t.TempDir()
	for _, project := range []string{"old", "fresh", "held"} {
		unlock, err := LockServiceStart(t.Context(), repo, "coop-"+project+"-12345678", true)
		if err != nil {
			t.Fatal(err)
		}
		if project != "held" {
			unlock()
		} else {
			defer unlock()
		}
	}
	workspace, err := ServiceLaunchLockPath(repo)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(workspace)
	key := strings.TrimSuffix(filepath.Base(workspace), serviceLaunchLockName)
	path := func(project string) string {
		return filepath.Join(dir, key+serviceStartLockInfix+"coop-"+project+"-12345678"+serviceStartLockSuffix)
	}
	dayAgo := time.Now().Add(-25 * time.Hour)
	for _, project := range []string{"old", "held"} {
		if err := os.Chtimes(path(project), dayAgo, dayAgo); err != nil {
			t.Fatal(err)
		}
	}
	if removed, err := sweepServiceLaunchLocks(dir, 100, time.Now()); err != nil || removed != 1 {
		t.Fatalf("sweep = %d, %v; want the day-old start lock nobody holds", removed, err)
	}
	for project, want := range map[string]bool{"old": false, "fresh": true, "held": true} {
		if _, err := os.Lstat(path(project)); (err == nil) != want {
			t.Errorf("start lock of %s exists = %v, want %v", project, err == nil, want)
		}
	}
}
