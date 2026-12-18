package networkstate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func networkWorktree(t *testing.T) (string, string) {
	t.Helper()
	main, git := gitrepo.NewCommitted(t)
	tree := filepath.Join(t.TempDir(), "linked")
	git("worktree", "add", "--detach", tree, "HEAD")
	return main, tree
}

func TestWorktreeNetworkApproval(t *testing.T) {
	main, tree := networkWorktree(t)
	s := openStore(t)
	rules := []egress.Rule{rule("one.example.org"), rule("two.example.org")}
	input := Admission{Requests: rules}
	if err := approve(s, main, egress.Filtered, rules, nil); err != nil {
		t.Fatal(err)
	}
	preview, err := s.admissionPreview(tree, input)
	if err != nil || preview.Pending != nil || preview.Mode != egress.Filtered {
		t.Fatalf("matching worktree: %+v, %v", preview, err)
	}
	snap, err := s.Admit(tree, input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadSnapshot(tree, snap.Fingerprint); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadSnapshot(main, snap.Fingerprint); err == nil {
		t.Fatal("worktree capture belongs to main")
	}
	if a, err := s.Approval(tree); err != nil || a != nil {
		t.Fatalf("wrote a grant: %+v %v", a, err)
	}
	if _, err := os.Lstat(filepath.Join(tree, ProjectApprovalMarker)); !os.IsNotExist(err) {
		t.Fatal("wrote a marker", err)
	}

	assertDenied := func(dir string, request Admission) {
		t.Helper()
		if p, err := s.admissionPreview(dir, request); err == nil && p.Pending == nil {
			t.Fatalf("preview accepted %+v", request)
		}
		if _, err := s.Admit(dir, request); err == nil {
			t.Fatalf("admitted %+v", request)
		}
	}
	assertDenied(tree, Admission{Requests: rules[:1]})
	assertDenied(tree, Admission{Requests: []egress.Rule{rule("other.example.org")}})
	assertDenied(tree, Admission{Requests: rules, ProjectMode: admissionMode(egress.Open)})
	assertDenied(tree, Admission{Requests: rules[:1], InvocationMode: admissionMode(egress.Filtered)})

	// A copy can name the original's admin directory, but the admin directory must name it back.
	pointer, err := os.ReadFile(filepath.Join(tree, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	copyDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(copyDir, ".git"), pointer, 0o600); err != nil {
		t.Fatal(err)
	}
	assertDenied(copyDir, input)
	admin := strings.TrimPrefix(strings.TrimSpace(string(pointer)), "gitdir: ")
	if err := os.Remove(filepath.Join(admin, "gitdir")); err != nil {
		t.Fatal(err)
	}
	assertDenied(tree, input)
}

func TestWorktreeNetworkForgetCaseAlias(t *testing.T) {
	main, tree := networkWorktree(t)
	alias := filepath.Join(filepath.Dir(tree), "LINKED")
	if _, err := os.Stat(alias); os.IsNotExist(err) {
		t.Skip("case-sensitive volume")
	}
	s := openStore(t)
	input := Admission{Requests: []egress.Rule{rule("one.example.org")}}
	if err := approve(s, main, egress.Filtered, input.Requests, nil); err != nil {
		t.Fatal(err)
	}
	withdraw(t, s, alias)
	if _, err := s.Admit(tree, input); err == nil {
		t.Fatal("inherited after withdrawal through another spelling of the worktree")
	}
	if _, err := s.Admit(alias, input); err == nil {
		t.Fatal("another spelling bypassed the worktree withdrawal")
	}
	if _, err := s.Admit(main, input); err != nil {
		t.Fatal("parent approval lost", err)
	}
}

func TestWorktreeNetworkLocalDecisions(t *testing.T) {
	for _, target := range []string{"parent withdrawal", "worktree withdrawal", "parent marker gone", "local approval", "orphan marker"} {
		t.Run(target, func(t *testing.T) {
			main, tree := networkWorktree(t)
			s := openStore(t)
			input := Admission{Requests: []egress.Rule{rule("one.example.org")}}
			if err := approve(s, main, egress.Filtered, input.Requests, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Admit(tree, input); err != nil {
				t.Fatal(err)
			}
			switch target {
			case "local approval":
				if err := approve(s, tree, egress.Filtered, []egress.Rule{rule("other.example.org")}, nil); err != nil {
					t.Fatal(err)
				}
			case "parent marker gone":
				if err := os.Remove(filepath.Join(main, ProjectApprovalMarker)); err != nil {
					t.Fatal(err)
				}
			case "orphan marker":
				if err := os.WriteFile(filepath.Join(tree, ProjectApprovalMarker), []byte("copy"), 0o600); err != nil {
					t.Fatal(err)
				}
			default:
				dir := main
				if target == "worktree withdrawal" {
					dir = tree
				}
				withdraw(t, s, dir)
				if dir == tree {
					if _, err := s.Admit(main, input); err != nil {
						t.Fatal("worktree revoked parent", err)
					}
				}
			}
			if p, err := s.admissionPreview(tree, input); err == nil && p.Pending == nil {
				t.Fatal("unexpected approval")
			}
			if _, err := s.Admit(tree, input); err == nil {
				t.Fatal("still admitted")
			}
		})
	}
}

func TestWorktreeNetworkModeAndCredentials(t *testing.T) {
	main, tree := networkWorktree(t)
	s := openStore(t)
	if err := approve(s, main, egress.Open, nil, nil); err != nil {
		t.Fatal(err)
	}
	explicit := Admission{ProjectMode: admissionMode(egress.Open)}
	if p, err := s.admissionPreview(tree, explicit); err != nil || p.Pending != nil || p.Mode != egress.Open {
		t.Fatalf("matching open request: %+v %v", p, err)
	}
	if p, err := s.admissionPreview(tree, Admission{}); err != nil || p.Mode != egress.Filtered || p.Approval != nil {
		t.Fatalf("omitted mode inherited open: %+v %v", p, err)
	}
	explicit.HostPreference = admissionMode(egress.None)
	if p, err := s.admissionPreview(tree, explicit); err != nil || p.Mode != egress.None {
		t.Fatalf("host offline: %+v %v", p, err)
	}

	secrets := required(map[string][]string{"GH_TOKEN": {"POST https://api.github.com/graphql"}})
	approveSecrets(t, s, main, egress.Open, secrets)
	if p, err := s.admissionPreview(tree, Admission{ProjectMode: admissionMode(egress.Open), Secrets: secrets}); err != nil || p.Pending == nil || p.Approval != nil {
		t.Fatalf("inherited credentials: %+v %v", p, err)
	}
}

func TestWorktreeNetworkServiceDefinition(t *testing.T) {
	main, tree := networkWorktree(t)
	s := openStore(t)
	rules := []egress.Rule{{To: egress.Destination{Service: "db"}, Protocol: "tcp", Ports: []int{5432}}}
	if err := approve(s, main, egress.Filtered, rules, nil); err != nil {
		t.Fatal(err)
	}
	services, err := approvalServiceDigests(rules)
	if err != nil {
		t.Fatal(err)
	}
	input := Admission{Requests: rules, Services: services}
	snap, err := s.Admit(tree, input)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.ServiceApproval(tree, snap.Grants)
	if err != nil || a == nil || a.Services["db"] != services["db"] {
		t.Fatal("missing service definition", err)
	}
	operator := egress.Grant{Rule: rules[0], Origins: []egress.Origin{{Kind: "operator"}}}
	operator.Rule.To.Service = "cache"
	if a, err := s.ServiceApproval(tree, []egress.Grant{operator}); err != nil || a != nil {
		t.Fatal("operator-only service received unrelated parent digests", err)
	}
	services["db"] = strings.Repeat("a", 64)
	if _, err := s.Admit(tree, input); err == nil {
		t.Fatal("changed service admitted")
	}
	other := rules[0]
	other.Ports = []int{5433}
	if err := approve(s, main, egress.Filtered, []egress.Rule{other}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ServiceApproval(tree, snap.Grants); err == nil {
		t.Fatal("service port no longer approved")
	}
	withdraw(t, s, main)
	if _, err := s.ServiceApproval(tree, snap.Grants); err == nil {
		t.Fatal("started a service after withdrawal")
	}
	if _, err := s.ServiceApproval(tree, []egress.Grant{operator}); err != nil {
		t.Fatal("operator-only service", err)
	}
	operator.Origins = append(operator.Origins, egress.Origin{Kind: "project"})
	if _, err := s.ServiceApproval(tree, []egress.Grant{operator}); err == nil {
		t.Fatal("operator origin hid a withdrawn project grant")
	}
}
