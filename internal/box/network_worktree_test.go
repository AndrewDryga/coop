package box

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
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

func TestLinkedWorktreeMountCopy(t *testing.T) {
	pinHome(t)
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	_, git := gitrepo.NewCommitted(t)
	tree := filepath.Join(t.TempDir(), "linked")
	git("worktree", "add", "--detach", tree)
	tree = realPath(t, tree)
	path := filepath.Join(tree, ".git")
	original := readFile(t, path)
	cfg := &config.Config{}
	var admission mountAdmission
	mounts, _, err := admission.prepare(cfg, tree, "/work", nil)
	if err != nil {
		t.Fatal(err)
	}
	cover := find(mounts, "/work/.git")
	if cover == nil || cover.Kind != Policy || !cover.RO || cover.Source != path {
		t.Fatalf("no read-only Git pointer: %+v", mounts)
	}
	if foldsCase(path) && !slices.Contains(cover.targets(), "/work/.GIT") {
		t.Fatal("missing case cover")
	}
	ops := defaultCompositionArtifactOps()
	ops.parent = t.TempDir()
	admission.policies, err = snapshotPolicyMounts(tree, mounts, ops)
	if err != nil || cover.Source == path || readFile(t, cover.Source) != original {
		t.Fatalf("private pointer copy: %q %v", cover.Source, err)
	}
	if err := admission.revalidate(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	compose := filepath.Join(tree, "compose.yaml")
	body := []byte("services:\n  app:\n    volumes: [.:/project]\n  db:\n    volumes: [./src:/src]\n")
	writeRepoFile(t, compose, string(body))
	writeRepoFile(t, filepath.Join(tree, "src/main"), "one")
	label := func(service string) string {
		return testDockerDefinition(t, tree, compose, body, []string{service})
	}
	app, db := label("app"), label("db")
	writeRepoFile(t, path, strings.TrimSuffix(original, "\n"))
	if label("app") == app || label("db") != db {
		t.Error("pointer change must refresh only the service sharing the worktree")
	}
	if admission.revalidate(t.Context(), cfg) == nil || readFile(t, cover.Source) != original {
		t.Error("a changed pointer was admitted or changed the snapshot")
	}
	writeRepoFile(t, path, original)
	replacement := filepath.Join(tree, "replacement")
	writeRepoFile(t, replacement, original)
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	if err := admission.revalidate(t.Context(), cfg); err == nil {
		t.Error("replaced pointer was accepted on a parked launch")
	}
	writeRepoFile(t, filepath.Join(tree, ".coopignore"), ".git\n")
	mounts, _, err = launchMounts(cfg, tree, "/work")
	if m := find(mounts, "/work/.git"); err != nil || m == nil || m.Kind != Decoy {
		t.Fatalf("hidden pointer became readable: %+v %v", mounts, err)
	}
}

func TestLinkedWorktreeServicePointerUsesReviewedSource(t *testing.T) {
	pinHome(t)
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	_, git := gitrepo.NewCommitted(t)
	tree := filepath.Join(realPath(t, t.TempDir()), "linked")
	git("worktree", "add", "--detach", tree)
	path := filepath.Join(tree, ".git")
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	data := []byte("services:\n  app:\n    volumes: [./.git:/pointer]\n")
	plans := &shadowPlans{}
	covers, _, _, err := plans.plan(tree, filepath.Join(tree, "compose.yaml"), data)
	if err != nil || len(covers["app"]) != 1 || covers["app"][0].bindSource != path {
		t.Fatalf("direct service mount: %+v %v", covers, err)
	}
	d := covers["app"][0]
	a := &appleStack{workspace: tree}
	pointer, err := a.policyCopy(d)
	if err != nil || string(pointer) != readFile(t, path) {
		t.Fatalf("pointer %q %v", pointer, err)
	}
	copyPath, err := (&shadowPlans{}).policySnapshot(tree, d)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(copyPath); err != nil || info.Mode().Perm() != 0444 {
		t.Fatalf("pointer permissions: %v %v", info, err)
	}
	if foldsCase(path) {
		writeRepoFile(t, filepath.Join(tree, ".coopignore"), ".git\n")
		alternate := strings.Replace(string(data), ".git", ".GIT", 1)
		decoys, _, _, err := (&shadowPlans{}).plan(tree, filepath.Join(tree, "compose.yaml"), []byte(alternate))
		if err != nil || len(decoys["app"]) != 1 || decoys["app"][0].bindSource != "" {
			t.Fatalf("alternate spelling exposed a hidden pointer: %+v %v", decoys, err)
		}
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".git.old", path); err != nil {
		t.Fatal(err)
	}
	if _, err := plans.policySnapshot(tree, d); err == nil {
		t.Error("Docker followed a replacement link")
	}
	if _, err := (&appleStack{workspace: tree}).policyCopy(d); err == nil {
		t.Error("Apple followed a replacement link")
	}
	if body, err := a.policyCopy(d); err != nil || string(body) != string(pointer) {
		t.Error("lost the approved copy during launch")
	}
}
