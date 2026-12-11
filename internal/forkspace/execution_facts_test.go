package forkspace

import (
	"os"
	"path/filepath"
	"testing"
)

// A running box's facts are kept in their own folder, read back by execution ID, removed when the
// box ends, and pruned once the execution has no record. The registry is never touched.
func TestExecutionFactsLifecycle(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	workspace := Workspace(repo, "perf")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(TestExecutionRegistryRootEnv, t.TempDir())
	execution, err := BeginExecution(repo, ExecutionSpec{Kind: ExecutionInteractive, Role: ExecutionRoleSandbox, Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	facts := ExecutionFacts{ID: execution.ID, Agent: "codex", Target: "codex:gpt-6/high@work", Stage: "work",
		Roles: []ExecutionFactsRole{{Name: "thinker", Mode: "consult", Target: "claude:fable-5.2/xhigh"}}}
	if err := WriteExecutionFacts(repo, facts); err != nil {
		t.Fatal(err)
	}
	// Facts a killed process left behind, for an execution with no record.
	stale := ExecutionFacts{ID: "0123456789abcdef0123456789abcdef", Agent: "claude"}
	root, err := OpenStateRoot(repo, executionFactsFolder, false)
	if err != nil {
		t.Fatal(err)
	}
	if f, err := root.Create(stale.ID + ".json"); err != nil {
		t.Fatal(err)
	} else {
		_, _ = f.WriteString(`{"version":1,"id":"` + stale.ID + `","agent":"claude"}`)
		_ = f.Close()
	}
	_ = root.Close()
	got := ReadExecutionFacts(repo)
	if f := got[execution.ID]; f.Target != facts.Target || f.Stage != "work" || len(f.Roles) != 1 || f.Roles[0].Mode != "consult" {
		t.Fatalf("read facts = %+v", got)
	}
	// The next write prunes what has no record.
	if err := WriteExecutionFacts(repo, facts); err != nil {
		t.Fatal(err)
	}
	if _, ok := ReadExecutionFacts(repo)[stale.ID]; ok {
		t.Error("facts of an execution with no record were kept")
	}
	if observations, problems := Executions(repo); len(problems) != 0 || len(observations) != 1 {
		t.Fatalf("the registry changed: %v %v", observations, problems)
	}
	RemoveExecutionFacts(repo, execution.ID)
	if len(ReadExecutionFacts(repo)) != 0 {
		t.Error("the facts outlived their removal")
	}
	if err := WriteExecutionFacts(repo, ExecutionFacts{ID: "../escape"}); err == nil {
		t.Error("facts were written under a name that is not an execution ID")
	}
	if err := EndExecution(repo, execution); err != nil {
		t.Fatal(err)
	}
}

// An editor session's facts carry its session and label, and facts written before those fields
// existed still read, with both empty.
func TestExecutionFactsSessionAndLabel(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(TestExecutionRegistryRootEnv, t.TempDir())
	begin := func() ExecutionRecord {
		t.Helper()
		execution, err := BeginExecution(repo, ExecutionSpec{Kind: ExecutionACP, Role: ExecutionRoleActive, Workspace: repo})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = EndExecution(repo, execution) })
		return execution
	}
	named, old := begin(), begin()
	if err := WriteExecutionFacts(repo, ExecutionFacts{ID: named.ID, Agent: "claude", Session: "acp-0123456789abcdef", Label: "Zed, coop"}); err != nil {
		t.Fatal(err)
	}
	root, err := OpenStateRoot(repo, executionFactsFolder, false)
	if err != nil {
		t.Fatal(err)
	}
	f, err := root.Create(old.ID + ".json")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"version":1,"id":"` + old.ID + `","agent":"claude","target":"claude:opus"}`)
	_ = f.Close()
	_ = root.Close()
	got := ReadExecutionFacts(repo)
	if f := got[named.ID]; f.Session != "acp-0123456789abcdef" || f.Label != "Zed, coop" {
		t.Errorf("an editor session's facts = %+v", f)
	}
	if f, ok := got[old.ID]; !ok || f.Target != "claude:opus" || f.Session != "" || f.Label != "" {
		t.Errorf("facts from before the fields = %+v (read: %v)", f, ok)
	}
	// The registry's own record is unchanged, so a Coop from before the fields still reads it.
	if observations, problems := Executions(repo); len(problems) != 0 || len(observations) != 2 {
		t.Fatalf("the registry = %v %v", observations, problems)
	}
}
