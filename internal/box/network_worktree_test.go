package box

import (
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func TestWorktreeNetworkAccess(t *testing.T) {
	cfg, _, root := admissionFixture(t)
	main, git := gitrepo.NewCommitted(t)
	tree := filepath.Join(t.TempDir(), "linked")
	git("worktree", "add", "--detach", tree)
	cfg.RepoOverride = tree
	const yaml = "box:\n  egress: filtered\n  egress_rules:\n    - to: {domain: example.com}\n      protocol: tls\n      ports: [443]\n"
	for _, dir := range []string{main, tree} {
		writeCopyFixture(t, filepath.Join(dir, ".agent", "project.yaml"), yaml)
	}
	rememberFilteredPosture(t, root, main, []egress.Rule{{To: egress.Destination{Domain: "example.com"}, Protocol: "tls", Ports: []int{443}}})
	check := func(wantPending bool) {
		t.Helper()
		access, err := ProjectNetworkAccess(t.Context(), cfg, tree)
		if err != nil || (access.Pending != nil) != wantPending {
			t.Fatalf("status: %+v, %v", access, err)
		}
		if !wantPending && (access.Source != AccessFromApproval || access.Approval == nil || len(access.Approval.Envelope) != 1 || len(access.Add)+len(access.Remove) != 0) {
			t.Fatalf("missing approved rules: %+v", access)
		}
		if needed, err := ProjectNetworkReviewNeeded(cfg, tree); err != nil || needed != wantPending {
			t.Fatalf("review: %t %v", needed, err)
		}
		if err := CheckNetworkApproval(cfg, RunSpec{Repo: tree}, NetworkAdmission{}); (err != nil) != wantPending {
			t.Fatalf("launch: %v", err)
		}
	}
	check(false)
	writeCopyFixture(t, filepath.Join(tree, ".agent", "project.yaml"), "box:\n  egress: open\n")
	check(true)
	writeCopyFixture(t, filepath.Join(tree, ".agent", "project.yaml"), yaml)
	check(false)
	writeCopyFixture(t, filepath.Join(tree, ".agent", "compose.yml"), "services:\n  db:\n    image: postgres:18\n    expose: [\"5432\"]\n")
	cfg.Network = true
	review, err := PreviewProjectNetwork(cfg, tree)
	if err != nil || review.Unchanged() || review.Before() != nil || len(review.After().Envelope) != 1 {
		t.Fatalf("service offer skipped review of a first local approval: %+v %v", review, err)
	}
	cfg.Network = false
	forget, err := ReviewProjectNetworkForget(tree)
	if err != nil {
		t.Fatal(err)
	}
	defer forget.Close()
	if err := forget.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err := CheckNetworkApproval(cfg, RunSpec{Repo: main}, NetworkAdmission{}); err != nil {
		t.Fatal("parent changed", err)
	}
}
