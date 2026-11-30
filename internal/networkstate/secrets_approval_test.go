package networkstate

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/egress"
)

func approveSecrets(t *testing.T, s *Store, project string, mode egress.Mode, secrets map[string][]string) {
	t.Helper()
	review, err := s.ReviewApproval(project, mode, nil, nil, nil, secrets, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Approve(context.Background(), project, mode, nil, nil, nil, secrets, nil, review.Digest); err != nil {
		t.Fatal(err)
	}
}

// box.secrets limits what a secret's real value can do, so it needs a person in every online mode:
// filtered and open alike, a one-off --egress open included. Offline reaches nothing.
func TestSecretsArePendingUntilApprovedInEveryOnlineMode(t *testing.T) {
	root, project := filepath.Join(t.TempDir(), "network"), t.TempDir()
	secrets := map[string][]string{"GH_TOKEN": {"POST https://api.github.com/graphql", "GET https://api.github.com/repos/o/r/**"}}
	open, offline := egress.Open, egress.None
	for name, input := range map[string]Admission{
		"default":         {Secrets: secrets},
		"one-off open":    {InvocationMode: &open, Secrets: secrets},
		"project open":    {ProjectMode: &open, Secrets: secrets},
		"host preference": {HostPreference: &open, Secrets: secrets},
	} {
		preview, err := PreviewAdmission(root, project, nil, input)
		if err != nil || preview.Pending == nil || name != "project open" && !strings.Contains(preview.Pending.Reason, "secrets") {
			t.Errorf("%s: unapproved secrets previewed %+v, %v; want pending", name, preview, err)
		}
	}
	if preview, err := PreviewAdmission(root, project, nil, Admission{InvocationMode: &offline, Secrets: secrets}); err != nil || preview.Pending != nil {
		t.Errorf("offline previewed %+v, %v; an offline box uses no secrets", preview, err)
	}

	s, err := Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	approveSecrets(t, s, project, egress.Filtered, secrets)
	reordered := map[string][]string{"GH_TOKEN": {"GET https://api.github.com/repos/o/r/**", "POST https://api.github.com/graphql"}}
	for name, input := range map[string]Admission{
		"same lines in another order": {Secrets: reordered},
		"one-off open":                {InvocationMode: &open, Secrets: secrets},
	} {
		if preview, err := PreviewAdmission(root, project, nil, input); err != nil || preview.Pending != nil {
			t.Errorf("%s: approved secrets previewed %+v, %v; want nothing pending", name, preview, err)
		}
	}
	for name, input := range map[string]Admission{
		"widened line":   {Secrets: map[string][]string{"GH_TOKEN": {"ANY https://api.github.com/**"}}},
		"another secret": {Secrets: map[string][]string{"GH_TOKEN": secrets["GH_TOKEN"], "NPM_TOKEN": {"GET https://registry.npmjs.org/**"}}},
		"removed block":  {},
		"one-off open":   {InvocationMode: &open, Secrets: map[string][]string{"GH_TOKEN": {"ANY https://api.github.com/**"}}},
	} {
		if preview, err := PreviewAdmission(root, project, nil, input); err != nil || preview.Pending == nil {
			t.Errorf("%s: a changed block previewed %+v, %v; want pending", name, preview, err)
		}
	}
}

func TestApprovalStoresSecretsCanonicallyAndRefusesATamperedRecord(t *testing.T) {
	s, project := openStore(t), t.TempDir()
	approveSecrets(t, s, project, egress.Open, map[string][]string{"GH_TOKEN": {"POST  https://API.github.com/graphql", "GET https://api.github.com/user"}})
	approval, err := s.PriorApproval(project)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"GH_TOKEN": {"GET https://api.github.com/user", "POST https://api.github.com/graphql"}}
	if !reflect.DeepEqual(approval.Secrets, want) {
		t.Fatalf("stored secrets = %v, want %v", approval.Secrets, want)
	}
	if _, err := s.ReviewApproval(project, egress.Filtered, nil, nil, nil, map[string][]string{"GH_TOKEN": {"GET http://api.github.com/user"}}, nil); err == nil {
		t.Fatal("a line Coop cannot read must not be reviewable")
	}

	data, err := s.read(approvalRecord(approval.ProjectID))
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(data), "GET https://api.github.com/user", "ANY https://API.github.com/**", 1)
	if err := s.publish(approvalRecord(approval.ProjectID), []byte(tampered), true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PriorApproval(project); err == nil || !strings.Contains(err.Error(), "secrets") {
		t.Fatalf("a record with non-canonical secrets read as %v; want a refusal", err)
	}
}

func TestOfflineProjectsDoNotAskToApproveSecrets(t *testing.T) {
	root, project := filepath.Join(t.TempDir(), "network"), t.TempDir()
	offline := egress.None
	preview, err := PreviewAdmission(root, project, nil, Admission{ProjectMode: &offline, Secrets: map[string][]string{"GH_TOKEN": {"GET https://api.github.com/user"}}})
	if err != nil || preview.Pending != nil {
		t.Fatalf("an offline project previewed %+v, %v; it reaches nothing, so its secrets ask for nothing", preview, err)
	}
}

func TestSecretsDigestFollowsTheCanonicalLines(t *testing.T) {
	a := SecretsDigest(map[string][]string{"GH_TOKEN": {"POST https://api.github.com/graphql", "GET https://api.github.com/user"}})
	b := SecretsDigest(map[string][]string{"GH_TOKEN": {"GET https://API.github.com/user", "POST https://api.github.com/graphql"}})
	c := SecretsDigest(map[string][]string{"GH_TOKEN": {"GET https://api.github.com/user"}})
	if a == "" || a != b || a == c || SecretsDigest(nil) != "" {
		t.Fatalf("digests a=%q b=%q c=%q none=%q", a, b, c, SecretsDigest(nil))
	}
}
