package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
)

func TestForkApprovalSnapshot(t *testing.T) {
	for _, isolated := range []bool{false, true} {
		boundary := "ordinary"
		if isolated {
			boundary = "isolated"
		}
		t.Run(boundary, func(t *testing.T) {
			t.Run("approval at creation is fork-local", func(t *testing.T) {
				repo := initRepo(t)
				writeForkNetworkPreflightProject(t, repo)
				commitForkNetworkPreflightFixture(t, repo)
				a := forkNetworkPreflightApp(t, repo)
				store := openForkApprovalSnapshotStore(t)
				approveForkApprovalSnapshotProject(t, store, repo)

				name := "approved"
				workspace := createForkApprovalSnapshotBoundary(t, repo, name, isolated)
				if err := checkForkApprovalSnapshot(a, workspace); err != nil {
					t.Fatalf("fork with the approved parent rules: %v", err)
				}
				assertForkApprovalSnapshotAnchor(t, store, repo, workspace)

				writeForkApprovalSnapshotRule(t, workspace, "changed.example")
				if err := checkForkApprovalSnapshot(a, workspace); err == nil || !strings.Contains(err.Error(), reviewIn(t, workspace)) {
					t.Fatalf("fork with changed rules = %v, want the approval refusal", err)
				}

				writeForkApprovalSnapshotRule(t, repo, "changed.example")
				commitForkNetworkPreflightFixture(t, repo)
				approveForkApprovalSnapshotProject(t, store, repo)
				if err := checkForkApprovalSnapshot(a, workspace); err == nil || !strings.Contains(err.Error(), reviewIn(t, workspace)) {
					t.Fatalf("fork after the parent approved changed rules = %v, want the fork-local approval refusal", err)
				}
			})

			t.Run("approval after creation is not inherited", func(t *testing.T) {
				repo := initRepo(t)
				writeForkNetworkPreflightProject(t, repo)
				commitForkNetworkPreflightFixture(t, repo)
				a := forkNetworkPreflightApp(t, repo)
				store := openForkApprovalSnapshotStore(t)

				workspace := createForkApprovalSnapshotBoundary(t, repo, "unapproved", isolated)
				if err := checkForkApprovalSnapshot(a, workspace); err == nil || !strings.Contains(err.Error(), reviewIn(t, workspace)) {
					t.Fatalf("fork created before parent approval = %v, want the approval refusal", err)
				}

				approveForkApprovalSnapshotProject(t, store, repo)
				if err := checkForkApprovalSnapshot(a, workspace); err == nil || !strings.Contains(err.Error(), reviewIn(t, workspace)) {
					t.Fatalf("earlier fork after the parent was approved = %v, want the approval refusal", err)
				}
				approval, err := store.Approval(workspace)
				if err != nil || approval != nil {
					t.Fatalf("earlier fork approval = (%+v, %v), want no inherited approval", approval, err)
				}
			})
		})
	}
}

// A fork's approvals are its own after creation. With a rule added that the parent never approved
// its loop starts on the fork's approval, without that rule; the fork's own coop approve reviews
// it, and the parent's has nothing to review. A request that replaces the approved rules is
// refused, naming the fork's checkout.
func TestForkApprovalRecoveryFollowsTheRefusal(t *testing.T) {
	repo := initRepo(t)
	writeForkNetworkPreflightProject(t, repo)
	commitForkNetworkPreflightFixture(t, repo)
	a := forkNetworkPreflightApp(t, repo)
	store := openForkApprovalSnapshotStore(t)
	approveForkApprovalSnapshotProject(t, store, repo)
	workspace := createForkApprovalSnapshotBoundary(t, repo, "recover", false)
	extra := "box:\n  egress: filtered\n  egress_rules:\n" +
		"    - to: {domain: fork.example}\n      protocol: tls\n      ports: [443]\n" +
		"    - to: {domain: extra.example}\n      protocol: tls\n      ports: [443]\n"
	if err := os.WriteFile(filepath.Join(workspace, project.File), []byte(extra), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkForkApprovalSnapshot(a, workspace); err != nil {
		t.Fatalf("fork with an extra rule = %v, want it to start on its approval", err)
	}
	yes := func(string) bool { return true }
	approve := func(folder string) string {
		t.Helper()
		here, err := box.ResolveRepo(folder) // what cd <folder> && coop approve reviews
		if err != nil {
			t.Fatal(err)
		}
		return captureStderr(t, func() {
			if code, err := a.approveProject(context.Background(), here, false, yes); code != 0 || err != nil {
				t.Fatalf("coop approve in %s = (%d, %v)", folder, code, err)
			}
		})
	}
	if output := approve(repo); !strings.Contains(output, netApproveUnchanged) {
		t.Fatalf("the parent's coop approve = %q, want nothing to review there", output)
	}
	if approval, err := store.Approval(workspace); err != nil || approval == nil || len(approval.Envelope) != 1 {
		t.Fatalf("the fork's approval after the parent's coop approve = %+v, %v; want its one rule and not the extra one", approval, err)
	}
	// The fork's review asks only for the rule the parent never approved.
	if review := approve(workspace); !strings.Contains(review, "+ extra.example:443") || strings.Contains(review, "+ fork.example") {
		t.Fatalf("the fork's review = %q, want only the extra rule new", review)
	}
	if err := checkForkApprovalSnapshot(a, workspace); err != nil {
		t.Fatalf("fork after following its refusal: %v", err)
	}
	writeForkApprovalSnapshotRule(t, workspace, "later.example")
	if err := checkForkApprovalSnapshot(a, workspace); err == nil || !strings.Contains(err.Error(), reviewIn(t, workspace)) {
		t.Fatalf("fork with a later rule = %v, want it refused again", err)
	}
}

// A fork recreated with --fresh is a new fork, so it takes what the parent has approved by then,
// not what its earlier namesake held.
func TestForkFreshTakesTheParentsApprovalsAgain(t *testing.T) {
	repo := initRepo(t)
	writeForkNetworkPreflightProject(t, repo)
	commitForkNetworkPreflightFixture(t, repo)
	a := forkNetworkPreflightApp(t, repo)
	signInCred(t, a.cfg, "claude", "default")
	store := openForkApprovalSnapshotStore(t)
	approveForkApprovalSnapshotProject(t, store, repo)
	workspace := createForkApprovalSnapshotBoundary(t, repo, "fresh", false)
	first, err := store.Approval(workspace)
	if err != nil || first == nil {
		t.Fatalf("first fork approval = %+v, %v", first, err)
	}
	writeForkApprovalSnapshotRule(t, repo, "later.example")
	// Only the request: coop approve keeps its marker out of Git, and this fixture approved directly.
	git(t, repo, "add", project.File)
	git(t, repo, "commit", "-qm", "request a later rule")
	approveForkApprovalSnapshotProject(t, store, repo)

	var code int
	var runErr error
	var stderr string
	stdout := captureStdout(t, func() {
		stderr = captureStderr(t, func() { code, runErr = a.forkCreate([]string{"fresh", "claude", "--fresh", "--yes"}) })
	})
	if !strings.Contains(stdout+stderr, "Recreate fork: fresh") || runErr != nil && strings.Contains(runErr.Error(), "approv") {
		t.Fatalf("fork --fresh = (%d, %v), want the fork recreated with the parent's current approval\n%s%s", code, runErr, stdout, stderr)
	}
	recreated, err := store.Approval(workspace)
	if err != nil || recreated == nil || recreated.ProjectAnchor == first.ProjectAnchor {
		t.Fatalf("recreated fork approval = %+v, %v; want a new snapshot of the parent's", recreated, err)
	}
	if err := checkForkApprovalSnapshot(a, workspace); err != nil {
		t.Fatalf("recreated fork with the parent's current rules: %v", err)
	}
}

func TestForkRefusedLoopListing(t *testing.T) {
	repo := initRepo(t)
	taskID := seedForkNetworkPreflightTask(t, repo)
	writeForkNetworkPreflightProject(t, repo)
	commitForkNetworkPreflightFixture(t, repo)
	a := forkNetworkPreflightApp(t, repo)
	t.Setenv(detachedChildEnv, "1")

	var code int
	var runErr error
	output := captureStdout(t, func() {
		captureStderr(t, func() {
			code, runErr = a.forkCreate([]string{"networked", "claude", "--loop", "-d"})
		})
	})
	if code != 1 || runErr == nil || !strings.Contains(runErr.Error(), forkReview(t, repo, "networked")) {
		t.Fatalf("detached fork refusal = (%d, %v), want the network approval refusal", code, runErr)
	}
	if strings.Contains(output, "Started fork") {
		t.Fatalf("refused detached fork reported a successful start:\n%s", output)
	}
	if pathExists(forkspace.PidPath(repo, "networked")) {
		t.Fatal("refused detached fork left a worker pid record")
	}
	assertForkNetworkTaskUnassigned(t, repo, taskID)

	reason, _, _ := strings.Cut(runErr.Error(), "\n")
	listing := captureStdout(t, func() {
		if code, err := a.forkctl().ForkLs(nil); code != 0 || err != nil {
			t.Fatalf("fork ls = (%d, %v)", code, err)
		}
	})
	if !strings.Contains(listing, "networked · stopped") || !strings.Contains(listing, reason) || strings.Contains(listing, "networked · idle") {
		t.Errorf("fork ls does not show the stopped fork and its approval refusal:\n%s", listing)
	}
}

// A new fork takes the parent's uses: and mcp: approvals once, at creation, under its own path, but
// not the producers the parent's coop up started, and not an approval the parent makes later. The
// approvals cover what was reviewed, so a fork whose project.yaml differs asks again.
func TestForkApprovalSnapshotCopiesUsesAndMCP(t *testing.T) {
	const yaml = "uses:\n  api:\n    repo: github.com/acme/api\n    env:\n      API_URL: api\n" +
		"mcp:\n  docs:\n    command: docs-mcp\n    env: {ROOT: /docs}\n"
	for _, isolated := range []bool{false, true} {
		boundary := "ordinary"
		if isolated {
			boundary = "isolated"
		}
		t.Run(boundary, func(t *testing.T) {
			ctx := context.Background()
			repo := initRepo(t)
			writeProjectYAML(t, repo, yaml)
			commitForkNetworkPreflightFixture(t, repo)
			forkNetworkPreflightApp(t, repo) // a private state and config home
			producer, err := box.ResolveRepo(initRepo(t))
			if err != nil {
				t.Fatal(err)
			}
			git(t, producer, "remote", "add", "origin", "git@github.com:acme/api.git")
			writeProjectYAML(t, producer, "serve:\n  ports:\n    - {port: 5173, name: api}\n")
			parent, err := box.ResolveRepo(repo)
			if err != nil {
				t.Fatal(err)
			}
			if err := box.SetUsesOverride(parent, "api", "", producer); err != nil {
				t.Fatal(err)
			}
			pending := func(checkout string) (uses, mcp bool) {
				t.Helper()
				p := mustLoad(t, checkout)
				usesReview, err := box.ReviewUses(ctx, checkout, p)
				if err != nil {
					t.Fatal(err)
				}
				mcpReview, err := box.ReviewProjectMCP(checkout, p, nil)
				if err != nil {
					t.Fatal(err)
				}
				return usesReview.Pending(), mcpReview.Pending()
			}
			fork := func(name string) string {
				t.Helper()
				checkout, err := box.ResolveRepo(createForkApprovalSnapshotBoundary(t, repo, name, isolated))
				if err != nil {
					t.Fatal(err)
				}
				return checkout
			}

			early := fork("early")
			usesReview, err := box.ReviewUses(ctx, parent, mustLoad(t, parent))
			if err != nil {
				t.Fatal(err)
			}
			if err := usesReview.Approve(); err != nil {
				t.Fatal(err)
			}
			mcpReview, err := box.ReviewProjectMCP(parent, mustLoad(t, parent), nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := mcpReview.Approve(); err != nil {
				t.Fatal(err)
			}
			if err := box.RecordStartedProducer(parent, box.StartedProducer{Name: "api", Path: producer, PID: 1, Start: "token", StartedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}

			approved := fork("approved")
			if uses, mcp := pending(approved); uses || mcp {
				t.Fatalf("fork of an approved parent: uses pending %v, mcp pending %v; want both approved", uses, mcp)
			}
			parentAt, err := box.PortsApprovedAt(parent, "api")
			if err != nil {
				t.Fatal(err)
			}
			if forkAt, err := box.PortsApprovedAt(approved, "api"); err != nil || parentAt.IsZero() || !forkAt.Equal(parentAt) {
				t.Errorf("fork ports approved at %v (%v), want the parent's %v", forkAt, err, parentAt)
			}
			if started, err := box.StartedProducers(approved); err != nil || len(started) != 0 {
				t.Errorf("fork started producers = %+v, %v; want the parent's left with the parent", started, err)
			}
			if started, err := box.StartedProducers(parent); err != nil || len(started) != 1 {
				t.Errorf("parent started producers = %+v, %v; want its one", started, err)
			}
			if uses, mcp := pending(early); !uses || !mcp {
				t.Errorf("fork created before the parent's approval: uses pending %v, mcp pending %v; want both asked", uses, mcp)
			}

			writeProjectYAML(t, approved, strings.Replace(yaml, "/docs", "/other", 1))
			if _, mcp := pending(approved); !mcp {
				t.Error("fork with changed mcp: servers is approved by the parent's snapshot")
			}
			writeProjectYAML(t, approved, strings.Replace(yaml, "    env:\n", "    start: auto\n    env:\n", 1))
			if uses, _ := pending(approved); !uses {
				t.Error("fork with a changed uses: entry is approved by the parent's snapshot")
			}
		})
	}
}

func openForkApprovalSnapshotStore(t *testing.T) *networkstate.Store {
	t.Helper()
	root, err := box.NetworkStatePath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := networkstate.Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close network state store: %v", err)
		}
	})
	return store
}

func approveForkApprovalSnapshotProject(t *testing.T, store *networkstate.Store, repo string) {
	t.Helper()
	reviewForkApprovalSnapshotProject(t, store, repo)()
}

// reviewForkApprovalSnapshotProject starts a review, as coop approve does before its question, and
// returns the approval of that review. The review alone already marks the checkout.
func reviewForkApprovalSnapshotProject(t *testing.T, store *networkstate.Store, repo string) (approve func()) {
	t.Helper()
	loaded, err := project.Load(repo)
	if err != nil {
		t.Fatal(err)
	}
	mode := egress.Mode(loaded.Box.Egress)
	review, err := store.ReviewApproval(repo, mode, loaded.Box.EgressRules, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := store.Approve(context.Background(), repo, mode, loaded.Box.EgressRules, nil, nil, nil, nil, review.Digest); err != nil {
			t.Error(err)
		}
	}
}

func createForkApprovalSnapshotBoundary(t *testing.T, repo, name string, isolated bool) string {
	t.Helper()
	unlock, err := forkspace.LockState(repo, name)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := setupForkBoundary(nil, repo, name, isolated); err != nil {
		t.Fatal(err)
	}
	if _, err := bindForkBoundary(repo, name, isolated); err != nil {
		t.Fatal(err)
	}
	return forkspace.Workspace(repo, name)
}

func checkForkApprovalSnapshot(a *app, repo string) error {
	return box.CheckNetworkApproval(a.cfg.Clone(), box.RunSpec{Repo: repo, NetworkAdmission: true}, box.NetworkAdmission{})
}

func assertForkApprovalSnapshotAnchor(t *testing.T, store *networkstate.Store, parent, child string) {
	t.Helper()
	parentApproval, err := store.Approval(parent)
	if err != nil || parentApproval == nil {
		t.Fatalf("parent approval = (%+v, %v), want an approval", parentApproval, err)
	}
	childApproval, err := store.Approval(child)
	if err != nil || childApproval == nil {
		t.Fatalf("fork approval = (%+v, %v), want a creation-time snapshot", childApproval, err)
	}
	if childApproval.ProjectAnchor == parentApproval.ProjectAnchor {
		t.Fatalf("fork reused the parent network anchor %q", parentApproval.ProjectAnchor)
	}
}

func writeForkApprovalSnapshotRule(t *testing.T, repo, domain string) {
	t.Helper()
	path := filepath.Join(repo, project.File)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	data := "box:\n  egress: filtered\n  egress_rules:\n    - to: {domain: " + domain + "}\n      protocol: tls\n      ports: [443]\n"
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}
