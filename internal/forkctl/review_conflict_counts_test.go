package forkctl

import (
	"encoding/json"
	"strings"
	"testing"
)

// A gated review whose temporary rebase conflicts still says what the fork changes: its own commit,
// files and lines against where it left the branch, in words and in --json, with the diff. Nothing
// was rebased, so the counts are the fork's, never the temporary copy's empty result.
func TestGatedReviewConflictShowsTheForksOwnCounts(t *testing.T) {
	repo, _, identity, c := reviewedForkForGate(t, "gate-counts")
	name := identity.Name
	commitInParent(t, repo, "feature.txt", "parent\n")
	plain, code, err := reviewCommandOutput(t, c, name, "--stat")
	if err != nil || code != 0 || !strings.Contains(plain, "  1 commit · 1 file · +1 −0\n") {
		t.Fatalf("ForkReview without --gate = (%d, %v)\n%s", code, err, plain)
	}
	out, code, err := reviewCommandOutput(t, c, name, "--gate", "--stat")
	if err != nil || code != 1 || !strings.Contains(out, "conflicts with main") {
		t.Fatalf("ForkReview --gate = (%d, %v), want (1, nil) and a conflict\n%s", code, err, out)
	}
	for _, want := range []string{"  1 commit · 1 file · +1 −0\n", "Files\n  code:\n    A  feature.txt  +1 -0\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("the conflicting review does not say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "0 files") {
		t.Errorf("the conflicting review counts the temporary copy:\n%s", out)
	}
	jsonOut, code, err := reviewCommandOutput(t, c, name, "--gate", "--json")
	var doc struct {
		Commits    []struct{ Subject string }
		Insertions int
		Deletions  int
		Files      []struct {
			Status, Path string
			Insertions   *int
		}
		Checks struct{ State string }
		Diff   string
	}
	if err != nil || code != 1 || json.Unmarshal([]byte(jsonOut), &doc) != nil {
		t.Fatalf("ForkReview --gate --json = (%d, %v)\n%s", code, err, jsonOut)
	}
	if doc.Checks.State != "conflict" || len(doc.Commits) != 1 || doc.Insertions != 1 || doc.Deletions != 0 ||
		len(doc.Files) != 1 || doc.Files[0].Path != "feature.txt" || doc.Files[0].Status != "A" ||
		doc.Files[0].Insertions == nil || *doc.Files[0].Insertions != 1 || !strings.Contains(doc.Diff, "+landed") {
		t.Errorf("ForkReview --gate --json of the conflict = %+v", doc)
	}
}
