package forkspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkerPoliciesFollowOnlyTheirOwnFork(t *testing.T) {
	repo := t.TempDir()
	makeCopy := func(id Identity) string {
		t.Helper()
		state, err := OpenStateRoot(repo, filepath.Join(WorkerDraftKey(id), strings.Repeat("a", 32)), true)
		if err != nil {
			t.Fatal(err)
		}
		defer state.Close()
		if _, err := OpenWorkerPolicies(state, "../checkout-deadbeef"); err == nil {
			t.Fatal("invalid checkout")
		}
		const checkout = "checkout-1234abcd"
		if err := state.Mkdir(checkout, 0700); err != nil {
			t.Fatal(err)
		}
		root, err := OpenWorkerPolicies(state, checkout)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		p := filepath.Join(root.Name(), "pin")
		if err := os.WriteFile(p, []byte("policy"), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	first := Identity{Name: "one", Generation: NewGeneration()}
	second := Identity{Name: "two", Generation: NewGeneration()}
	p, q := makeCopy(first), makeCopy(second)
	if err := RemoveLeftoverRecordsLocked(repo, first.Name, first); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		t.Fatalf("still present: %v", err)
	}
	if data, err := os.ReadFile(q); err != nil || string(data) != "policy" {
		t.Fatal("another fork lost its pin")
	}
	if err := RemoveLeftoverRecordsLocked(repo, second.Name, second); err != nil {
		t.Fatal(err)
	}
}
