package networkstate

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/project"
	"golang.org/x/crypto/ssh"
)

func testHostKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

const testClientKey = "SHA256:+DiY3wvvV6TuJJhbpZisF/zLDA0zPMSvHdkr4UvCOqU"

func testGrant(t *testing.T, host string) (SSHGrant, project.SSHHost) {
	t.Helper()
	entry := project.SSHHost{Host: host, Port: 22}
	grant := SSHRequest(entry)
	grant.UseKey, grant.HostKeys = testClientKey, []string{HostKeyLine(testHostKey(t))}
	return grant, entry
}

func approveSSH(t *testing.T, s *Store, dir string, mode egress.Mode, grants []SSHGrant) {
	t.Helper()
	review, err := s.ReviewApproval(dir, mode, nil, nil, nil, nil, grants)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Approve(context.Background(), dir, mode, nil, nil, nil, nil, grants, review.Digest); err != nil {
		t.Fatal(err)
	}
}

// box.ssh limits where a key from the person's agent signs, so like box.secrets every online mode
// compares it, and any change to the request half — a narrowing included — needs a person again.
func TestSSHIsPendingUntilApprovedAndOnEveryChange(t *testing.T) {
	root, dir := filepath.Join(t.TempDir(), "network"), t.TempDir()
	grant, entry := testGrant(t, "github.com")
	open, offline := egress.Open, egress.None
	for name, input := range map[string]Admission{
		"default":      {SSH: []project.SSHHost{entry}},
		"one-off open": {InvocationMode: &open, SSH: []project.SSHHost{entry}},
	} {
		preview, err := PreviewAdmission(root, dir, nil, input)
		if err != nil || preview.Pending == nil || preview.Pending.Reason != "this project asks to use SSH keys in ways that have not been approved" ||
			preview.Pending.Cause != ".agent/project.yaml requests changes to where its SSH keys may be used." {
			t.Errorf("%s: unapproved box.ssh previewed %+v, %v; want the SSH pending refusal", name, preview.Pending, err)
		}
	}
	for name, input := range map[string]Admission{
		"one-off offline": {InvocationMode: &offline, SSH: []project.SSHHost{entry}},
		"project offline": {ProjectMode: &offline, SSH: []project.SSHHost{entry}},
	} {
		if preview, err := PreviewAdmission(root, dir, nil, input); err != nil || preview.Pending != nil {
			t.Errorf("%s: previewed %+v, %v; an offline box reaches no SSH host", name, preview.Pending, err)
		}
	}

	s, err := Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	approveSSH(t, s, dir, egress.Filtered, []SSHGrant{grant})
	if preview, err := PreviewAdmission(root, dir, nil, Admission{SSH: []project.SSHHost{entry}}); err != nil || preview.Pending != nil {
		t.Fatalf("approved box.ssh previewed %+v, %v; want nothing pending", preview.Pending, err)
	}
	if _, err := s.Admit(dir, Admission{SSH: []project.SSHHost{entry}}); err != nil {
		t.Fatalf("an approved box.ssh did not admit: %v", err)
	}
	other := project.SSHHost{Host: "deploy.example.com", Port: 22}
	for name, change := range map[string]func(project.SSHHost) []project.SSHHost{
		"added":     func(h project.SSHHost) []project.SSHHost { return []project.SSHHost{h, other} },
		"removed":   func(project.SSHHost) []project.SSHHost { return nil },
		"host":      func(h project.SSHHost) []project.SSHHost { h.Host = "gitlab.com"; return []project.SSHHost{h} },
		"port":      func(h project.SSHHost) []project.SSHHost { h.Port = 443; return []project.SSHHost{h} },
		"user":      func(h project.SSHHost) []project.SSHHost { h.User = "git"; return []project.SSHHost{h} },
		"key":       func(h project.SSHHost) []project.SSHHost { h.Key = testClientKey; return []project.SSHHost{h} },
		"host_key":  func(h project.SSHHost) []project.SSHHost { h.HostKey = testClientKey; return []project.SSHHost{h} },
		"approve":   func(h project.SSHHost) []project.SSHHost { h.Approve = "always"; return []project.SSHHost{h} },
		"one-off o": func(h project.SSHHost) []project.SSHHost { h.User = "root"; return []project.SSHHost{h} },
	} {
		input := Admission{SSH: change(entry)}
		if name == "one-off o" {
			input.InvocationMode = &open
		}
		if preview, err := PreviewAdmission(root, dir, nil, input); err != nil || preview.Pending == nil {
			t.Errorf("%s: a changed box.ssh previewed %+v, %v; want pending", name, preview.Pending, err)
		}
	}
}

// An entry the person left unpinned is absent from the approval, so the file still asks for it.
func TestSSHLeftOutOfTheApprovalStaysPending(t *testing.T) {
	root, dir := filepath.Join(t.TempDir(), "network"), t.TempDir()
	grant, entry := testGrant(t, "github.com")
	_, unpinned := testGrant(t, "deploy.example.com")
	s, err := Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	approveSSH(t, s, dir, egress.Filtered, []SSHGrant{grant})
	preview, err := PreviewAdmission(root, dir, nil, Admission{SSH: []project.SSHHost{entry, unpinned}})
	if err != nil || preview.Pending == nil || !strings.Contains(preview.Pending.Reason, "SSH keys") {
		t.Fatalf("a partly approved box.ssh previewed %+v, %v; want pending", preview.Pending, err)
	}
}

func TestApprovalStoresSSHCanonicallyAndRefusesATamperedRecord(t *testing.T) {
	s, dir := openStore(t), t.TempDir()
	b, _ := testGrant(t, "b.example.com")
	a, _ := testGrant(t, "a.example.com")
	second := testHostKey(t)
	a.HostKeys = append(a.HostKeys, HostKeyLine(second), a.HostKeys[0])
	approveSSH(t, s, dir, egress.Open, []SSHGrant{b, a})
	approval, err := s.PriorApproval(dir)
	if err != nil {
		t.Fatal(err)
	}
	want, err := CanonicalSSH([]SSHGrant{a, b})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(approval.SSH, want) || approval.SSH[0].Host != "a.example.com" || len(approval.SSH[0].HostKeys) != 2 {
		t.Fatalf("stored ssh = %+v, want %+v", approval.SSH, want)
	}

	data, err := s.read(approvalRecord(approval.ProjectID))
	if err != nil {
		t.Fatal(err)
	}
	// Sorted host keys the other way round: the same grant, but not the canonical record.
	keys := approval.SSH[0].HostKeys
	tampered := strings.Replace(string(data), `"`+keys[0]+`","`+keys[1]+`"`, `"`+keys[1]+`","`+keys[0]+`"`, 1)
	if tampered == string(data) {
		t.Fatal("test did not change the record")
	}
	if err := s.publish(approvalRecord(approval.ProjectID), []byte(tampered), true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PriorApproval(dir); err == nil || err.Error() != "invalid network approval ssh" {
		t.Fatalf("a record with non-canonical ssh read as %v; want a refusal", err)
	}
}

func TestCanonicalSSHRefusesWhatTheProxyCouldNotEnforce(t *testing.T) {
	key := testHostKey(t)
	good := SSHGrant{Host: "github.com", Port: 22, UseKey: testClientKey, HostKeys: []string{HostKeyLine(key)}}
	if _, err := CanonicalSSH([]SSHGrant{good}); err != nil {
		t.Fatal(err)
	}
	if got, err := CanonicalSSH(nil); got != nil || err != nil {
		t.Fatalf("no grants = %v, %v", got, err)
	}
	many := make([]string, maxSSHHostKeys+1)
	for i := range many {
		many[i] = HostKeyLine(testHostKey(t))
	}
	for name, edit := range map[string]func(*SSHGrant){
		"upper-case host":        func(g *SSHGrant) { g.Host = "GitHub.com" },
		"address host":           func(g *SSHGrant) { g.Host = "10.0.0.5" },
		"port 0":                 func(g *SSHGrant) { g.Port = 0 },
		"bad user":               func(g *SSHGrant) { g.User = "a b" },
		"bad key":                func(g *SSHGrant) { g.Key = "abc" },
		"bad host_key":           func(g *SSHGrant) { g.HostKey = "abc" },
		"no client key":          func(g *SSHGrant) { g.UseKey = "" },
		"client key not key:":    func(g *SSHGrant) { g.Key = "SHA256:" + strings.Repeat("A", 43) },
		"no host keys":           func(g *SSHGrant) { g.HostKeys = nil },
		"too many host keys":     func(g *SSHGrant) { g.HostKeys = many },
		"unparsable host key":    func(g *SSHGrant) { g.HostKeys = []string{"ssh-ed25519 AAAA"} },
		"host key with comment":  func(g *SSHGrant) { g.HostKeys = []string{HostKeyLine(key) + " me@host"} },
		"host_key not pinned":    func(g *SSHGrant) { g.HostKey = testClientKey },
		"host key with options":  func(g *SSHGrant) { g.HostKeys = []string{"restrict " + HostKeyLine(key)} },
		"two lines in one entry": func(g *SSHGrant) { g.HostKeys = []string{HostKeyLine(key) + "\n" + HostKeyLine(key)} },
	} {
		grant := good
		grant.HostKeys = append([]string(nil), good.HostKeys...)
		edit(&grant)
		if _, err := CanonicalSSH([]SSHGrant{grant}); err == nil {
			t.Errorf("%s: CanonicalSSH accepted %+v", name, grant)
		}
	}
	if _, err := CanonicalSSH([]SSHGrant{good, good}); err == nil || !strings.Contains(err.Error(), "github.com:22 twice") {
		t.Fatalf("a host twice = %v", err)
	}
	pinned := good
	pinned.HostKey = ssh.FingerprintSHA256(key)
	if _, err := CanonicalSSH([]SSHGrant{pinned}); err != nil {
		t.Fatalf("host_key naming the pinned key refused: %v", err)
	}
}

// Every field of a grant is part of what the person approved, so each one changes the digest a
// supervisor compares and the review digest Approve checks.
func TestSSHDigestCoversEveryField(t *testing.T) {
	key := testHostKey(t)
	base := SSHGrant{Host: "github.com", Port: 22, UseKey: testClientKey, HostKeys: []string{HostKeyLine(key)}}
	digest := SSHDigest([]SSHGrant{base})
	if digest == "" || SSHDigest(nil) != "" {
		t.Fatalf("digest = %q, none = %q", digest, SSHDigest(nil))
	}
	other := "SHA256:" + strings.Repeat("B", 43)
	for name, edit := range map[string]func(*SSHGrant){
		"host":      func(g *SSHGrant) { g.Host = "gitlab.com" },
		"port":      func(g *SSHGrant) { g.Port = 2222 },
		"user":      func(g *SSHGrant) { g.User = "git" },
		"key":       func(g *SSHGrant) { g.Key, g.UseKey = other, other },
		"host_key":  func(g *SSHGrant) { g.HostKey = ssh.FingerprintSHA256(key) },
		"always":    func(g *SSHGrant) { g.Always = true },
		"use_key":   func(g *SSHGrant) { g.UseKey = other },
		"host_keys": func(g *SSHGrant) { g.HostKeys = []string{HostKeyLine(testHostKey(t))} },
	} {
		grant := base
		edit(&grant)
		if got := SSHDigest([]SSHGrant{grant}); got == "" || got == digest {
			t.Errorf("%s: digest %q did not change", name, got)
		}
	}

	s, dir := openStore(t), t.TempDir()
	first, err := s.ReviewApproval(dir, egress.Filtered, nil, nil, nil, nil, []SSHGrant{base})
	if err != nil {
		t.Fatal(err)
	}
	changed := base
	changed.UseKey = other
	second, err := s.ReviewApproval(dir, egress.Filtered, nil, nil, nil, nil, []SSHGrant{changed})
	if err != nil {
		t.Fatal(err)
	}
	if first.Digest == second.Digest {
		t.Fatal("the review digest does not cover the SSH grants")
	}
	if err := s.Approve(context.Background(), dir, egress.Filtered, nil, nil, nil, nil, []SSHGrant{changed}, first.Digest); err != ErrApprovalChanged {
		t.Fatalf("approving other grants with a review's digest = %v, want ErrApprovalChanged", err)
	}
}

func TestForkSnapshotCarriesTheSSHGrants(t *testing.T) {
	s := openStore(t)
	parent, fork := forkApprovalDir(t), forkApprovalDir(t)
	grant, entry := testGrant(t, "github.com")
	approveSSH(t, s, parent, egress.Filtered, []SSHGrant{grant})
	if err := s.SnapshotForkApprovals(t.Context(), parent, fork, "coop-fork-filtered"); err != nil {
		t.Fatal(err)
	}
	child, err := s.Approval(fork)
	if err != nil || child == nil || !reflect.DeepEqual(child.SSH, []SSHGrant{grant}) {
		t.Fatalf("fork approval = %+v, %v; want the parent's SSH grants", child, err)
	}
	if _, err := s.Admit(fork, Admission{SSH: []project.SSHHost{entry}}); err != nil {
		t.Fatalf("fork could not use the SSH grants approved at creation: %v", err)
	}
}
