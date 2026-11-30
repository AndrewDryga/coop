package box

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"golang.org/x/crypto/ssh"
)

var (
	sshKeyA = sshagent.AgentKey{Fingerprint: "SHA256:" + strings.Repeat("A", 43), Type: "ED25519", Comment: "andrew@mac"}
	sshKeyB = sshagent.AgentKey{Fingerprint: "SHA256:" + strings.Repeat("B", 43), Type: "RSA", Comment: "work"}
)

func sshTestHostKey(t *testing.T) string {
	t.Helper()
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	return networkstate.HostKeyLine(key)
}

func fakeSSHAgent(t *testing.T, keys []sshagent.AgentKey, err error) {
	t.Helper()
	previous := sshAgentKeys
	sshAgentKeys = func() ([]sshagent.AgentKey, error) { return keys, err }
	t.Cleanup(func() { sshAgentKeys = previous })
}

func TestPlanSSHChoosesTheClientKeyByTheOneKeyRule(t *testing.T) {
	github := project.SSHHost{Host: "github.com", Port: 22}
	withKey := project.SSHHost{Host: "github.com", Port: 22, Key: sshKeyB.Fingerprint}
	for name, tc := range map[string]struct {
		host      project.SSHHost
		keys      []sshagent.AgentKey
		agentErr  error
		key       string
		held      bool
		problem   string
		needsKeys bool
	}{
		"one key":           {host: github, keys: []sshagent.AgentKey{sshKeyA}, key: sshKeyA.Fingerprint, held: true, needsKeys: true},
		"key: in the agent": {host: withKey, keys: []sshagent.AgentKey{sshKeyA, sshKeyB}, key: sshKeyB.Fingerprint, held: true, needsKeys: true},
		"key: not held":     {host: withKey, keys: nil, key: sshKeyB.Fingerprint, needsKeys: true},
		"several keys": {host: github, keys: []sshagent.AgentKey{sshKeyA, sshKeyB},
			problem: "box.ssh github.com names no key, and your SSH agent holds 2 keys. Choose one with key: in .agent/project.yaml:\n" +
				"  " + sshKeyA.Fingerprint + "  andrew@mac (ED25519)\n  " + sshKeyB.Fingerprint + "  work (RSA)"},
		"no keys": {host: github,
			problem: "box.ssh github.com names no key, and your SSH agent holds no keys. Add one with ssh-add, or add key: to .agent/project.yaml."},
		"no agent": {host: github, agentErr: sshagent.ErrNoAgent,
			problem: "box.ssh github.com names no key, and Coop could not reach your SSH agent (SSH_AUTH_SOCK is not set) to choose one. Start your agent and add a key with ssh-add, or add key: to .agent/project.yaml."},
	} {
		plan := planSSH([]project.SSHHost{tc.host}, nil, tc.keys, tc.agentErr)
		entry := plan.Entries[0]
		if entry.Key.Fingerprint != tc.key || entry.Held != tc.held || entry.KeyProblem != tc.problem || entry.NeedsHostKeys() != tc.needsKeys || !entry.Changed {
			t.Errorf("%s: entry = %+v", name, entry)
		}
		if len(plan.Settled()) != 0 {
			t.Errorf("%s: a host with no pinned keys was settled before any scan", name)
		}
	}
	port := planSSH([]project.SSHHost{{Host: "deploy.example.com", Port: 2222}}, nil, nil, nil)
	if !strings.HasPrefix(port.Entries[0].KeyProblem, "box.ssh deploy.example.com:2222 names no key") {
		t.Fatalf("a host on another port is named without it: %q", port.Entries[0].KeyProblem)
	}
}

func TestPlanSSHCarriesWhatWasApprovedAndOffersARepick(t *testing.T) {
	pinned, other := sshTestHostKey(t), sshTestHostKey(t)
	approved := networkstate.SSHGrant{Host: "github.com", Port: 22, UseKey: sshKeyA.Fingerprint, HostKeys: []string{pinned, other}}
	gone := networkstate.SSHGrant{Host: "old.example.com", Port: 22, UseKey: sshKeyA.Fingerprint, HostKeys: []string{pinned}}
	prior := &networkstate.Approval{SSH: []networkstate.SSHGrant{approved, gone}}
	github := project.SSHHost{Host: "github.com", Port: 22}

	// Unchanged, key still held, even beside a newly added key: nothing to ask, nothing widens.
	plan := planSSH([]project.SSHHost{github}, prior, []sshagent.AgentKey{sshKeyB, sshKeyA}, nil)
	entry := plan.Entries[0]
	if entry.Changed || entry.Key != sshKeyA || entry.NeedsHostKeys() || plan.Repicks() || len(entry.Pinned) != 2 {
		t.Fatalf("unchanged entry = %+v", entry)
	}
	if settled := plan.Settled(); len(settled) != 1 || settled[0].UseKey != sshKeyA.Fingerprint || len(settled[0].HostKeys) != 2 {
		t.Fatalf("settled = %+v", settled)
	}
	if len(plan.Removed) != 1 || plan.Removed[0].Host != "old.example.com" {
		t.Fatalf("removed = %+v", plan.Removed)
	}

	// The approved key is gone and the agent holds one other key: offer it.
	plan = planSSH([]project.SSHHost{github}, prior, []sshagent.AgentKey{sshKeyB}, nil)
	if entry := plan.Entries[0]; entry.Repick == nil || *entry.Repick != sshKeyB || entry.Held || !plan.Repicks() || entry.KeyNote != "" {
		t.Fatalf("missing key with one other = %+v", entry)
	}
	// Gone, and several keys: keep the approved key and say why nothing is offered.
	plan = planSSH([]project.SSHHost{github}, prior, []sshagent.AgentKey{sshKeyB, {Fingerprint: "SHA256:" + strings.Repeat("C", 43)}}, nil)
	if entry := plan.Entries[0]; entry.Repick != nil || entry.KeyProblem != "" || !strings.Contains(entry.KeyNote, "holds 2 keys") || len(plan.Settled()) != 1 {
		t.Fatalf("missing key with several = %+v", entry)
	}

	// A changed user keeps the pinned keys; it is a changed request, not a new server.
	changed := planSSH([]project.SSHHost{{Host: "github.com", Port: 22, User: "git"}}, prior, []sshagent.AgentKey{sshKeyA}, nil)
	if entry := changed.Entries[0]; !entry.Changed || entry.NeedsHostKeys() {
		t.Fatalf("changed user = %+v", entry)
	}
	// host_key: narrows the pins to that key, and a fingerprint no pin has needs the server read.
	fingerprint := func(line string) string {
		key, err := networkstate.ParseHostKeyLine(line)
		if err != nil {
			t.Fatal(err)
		}
		return ssh.FingerprintSHA256(key)
	}
	narrowed := planSSH([]project.SSHHost{{Host: "github.com", Port: 22, HostKey: fingerprint(other)}}, prior, []sshagent.AgentKey{sshKeyA}, nil)
	if entry := narrowed.Entries[0]; len(entry.Pinned) != 1 || entry.Pinned[0] != other {
		t.Fatalf("host_key did not narrow the pins: %+v", entry)
	}
	rotated := planSSH([]project.SSHHost{{Host: "github.com", Port: 22, HostKey: sshKeyB.Fingerprint}}, prior, []sshagent.AgentKey{sshKeyA}, nil)
	if !rotated.Entries[0].NeedsHostKeys() {
		t.Fatalf("a host_key no pin has must be read from the server: %+v", rotated.Entries[0])
	}
	// Another port is another server.
	other22 := planSSH([]project.SSHHost{{Host: "github.com", Port: 443}}, prior, []sshagent.AgentKey{sshKeyA}, nil)
	if !other22.Entries[0].NeedsHostKeys() {
		t.Fatal("a new port reused another port's pins")
	}
}

func TestSSHGrantsConvertsForTheProxy(t *testing.T) {
	pinned := sshTestHostKey(t)
	got := SSHGrants([]networkstate.SSHGrant{{Host: "deploy.example.com", Port: 2222, User: "deploy", Key: sshKeyA.Fingerprint,
		HostKey: "ignored", Always: true, UseKey: sshKeyA.Fingerprint, HostKeys: []string{pinned}}})
	want := sshagent.Grant{Host: "deploy.example.com", Port: 2222, User: "deploy", UseKey: sshKeyA.Fingerprint, HostKeys: []string{pinned}, Always: true}
	if len(got) != 1 || got[0].Host != want.Host || got[0].Port != want.Port || got[0].User != want.User || got[0].UseKey != want.UseKey ||
		len(got[0].HostKeys) != 1 || got[0].HostKeys[0] != pinned || !got[0].Always {
		t.Fatalf("SSHGrants = %+v, want %+v", got, want)
	}
	// The proxy accepts what an approval stores.
	if _, err := sshagent.New(got, func() (io.ReadWriteCloser, error) { return nil, errors.New("unused") }, nil, nopRecorder{}); err != nil {
		t.Fatalf("the proxy refused converted grants: %v", err)
	}
}

type nopRecorder struct{}

func (nopRecorder) Record(sshagent.Event) {}

const sshProjectYAML = "box:\n  ssh:\n    - host: github.com\n"

// A box.ssh nobody approved stops every online launch before anything starts, a one-off
// --egress open included.
func TestAdmitNetworkRefusesUnapprovedSSH(t *testing.T) {
	open := egress.Open
	for name, options := range map[string]NetworkAdmission{"filtered": {}, "one-off open": {InvocationMode: &open}} {
		t.Run(name, func(t *testing.T) {
			cfg, repo, root := admissionFixture(t)
			writeCopyFixture(t, filepath.Join(repo, ".agent", "project.yaml"), sshProjectYAML)
			capture, err := admitFixture(t, cfg, repo, options)
			if capture != nil || err == nil || !strings.Contains(err.Error(),
				"cannot start because this project asks to use SSH keys in ways that have not been approved\n\n  Review it: coop approve") {
				t.Fatalf("unapproved box.ssh admitted, or refused without the review: %v", err)
			}
			if _, statErr := os.Stat(root); !os.IsNotExist(statErr) {
				t.Fatal("a refused launch created authority state", statErr)
			}
		})
	}
	offline := egress.None
	cfg, repo, _ := admissionFixture(t)
	writeCopyFixture(t, filepath.Join(repo, ".agent", "project.yaml"), sshProjectYAML)
	if _, err := admitFixture(t, cfg, repo, NetworkAdmission{InvocationMode: &offline}); err != nil && strings.Contains(err.Error(), "SSH") {
		t.Fatalf("an offline run asked about SSH: %v", err)
	}
}

// The review shows the plan before anything is contacted; what the person settles afterwards
// replaces the SSH grants, and once stored the launch is no longer pending.
func TestReviewStoresTheSettledSSHGrants(t *testing.T) {
	fakeSSHAgent(t, []sshagent.AgentKey{sshKeyA}, nil)
	cfg, repo, root := postureFixture(t, sshProjectYAML)
	review, err := ReviewProjectNetworkContext(t.Context(), cfg, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer review.Close()
	plan := review.SSHPlan()
	if len(plan.Entries) != 1 || !plan.Entries[0].NeedsHostKeys() || plan.Entries[0].Key != sshKeyA || len(review.SSHGrants()) != 0 {
		t.Fatalf("plan = %+v, grants = %+v", plan, review.SSHGrants())
	}
	grant := plan.Entries[0].Grant(sshKeyA.Fingerprint, []string{sshTestHostKey(t)})
	if err := review.UseSSH([]networkstate.SSHGrant{grant}); err != nil {
		t.Fatal(err)
	}
	if got := review.After().SSH; len(got) != 1 || got[0].UseKey != sshKeyA.Fingerprint {
		t.Fatalf("review after = %+v", got)
	}
	if err := review.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	access, err := ProjectNetworkAccess(t.Context(), cfg, repo)
	if err != nil || access.Pending != nil {
		t.Fatalf("after approval access = %+v, %v; want nothing pending", access.Pending, err)
	}
	again, err := ReviewProjectNetworkContext(t.Context(), cfg, repo)
	if err != nil || !again.Unchanged() {
		t.Fatalf("second review = %+v, %v; want nothing to approve", again, err)
	}
	_ = again.Close()
	_ = root
}

// An editor's holding child runs nothing a project's file asks for, box.ssh included.
func TestHoldingAdmissionDropsTheSSHHosts(t *testing.T) {
	held := holdingAdmission(networkstate.Admission{SSH: []project.SSHHost{{Host: "github.com", Port: 22}},
		Secrets: map[string][]string{"GH_TOKEN": {"GET https://api.github.com/user"}}})
	if held.SSH != nil || held.Secrets != nil {
		t.Fatalf("holding admission = %+v; want no SSH hosts and no secrets", held)
	}
}

// A partial approval, the person refusing every host key, stores the review as shown — without the
// host — and the launch keeps stopping.
func TestReviewWithoutAnUnpinnedSSHHostKeepsItPending(t *testing.T) {
	fakeSSHAgent(t, []sshagent.AgentKey{sshKeyA}, nil)
	cfg, repo, _ := postureFixture(t, sshProjectYAML)
	review, err := ReviewProjectNetworkContext(t.Context(), cfg, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer review.Close()
	if err := review.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	access, err := ProjectNetworkAccess(t.Context(), cfg, repo)
	if err != nil || access.Pending == nil || !strings.Contains(access.Pending.Reason, "SSH keys") {
		t.Fatalf("after a partial approval access = %+v, %v; want SSH pending", access.Pending, err)
	}
}

// Settling SSH after the yes never carries along an approval stored meanwhile.
func TestUseSSHRefusesAfterTheApprovalChanged(t *testing.T) {
	fakeSSHAgent(t, []sshagent.AgentKey{sshKeyA}, nil)
	cfg, repo, root := postureFixture(t, sshProjectYAML)
	review, err := ReviewProjectNetworkContext(t.Context(), cfg, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer review.Close()
	rememberFilteredPosture(t, root, repo, nil)
	grant := review.SSHPlan().Entries[0].Grant(sshKeyA.Fingerprint, []string{sshTestHostKey(t)})
	if err := review.UseSSH([]networkstate.SSHGrant{grant}); !errors.Is(err, networkstate.ErrApprovalChanged) {
		t.Fatalf("UseSSH after another approval = %v, want ErrApprovalChanged", err)
	}
}

// An approved key the agent no longer holds is a question even when the file is unchanged.
func TestReviewOffersARepickForAnUnchangedFile(t *testing.T) {
	fakeSSHAgent(t, []sshagent.AgentKey{sshKeyA}, nil)
	cfg, repo, _ := postureFixture(t, sshProjectYAML)
	review, err := ReviewProjectNetworkContext(t.Context(), cfg, repo)
	if err != nil {
		t.Fatal(err)
	}
	grant := review.SSHPlan().Entries[0].Grant(sshKeyA.Fingerprint, []string{sshTestHostKey(t)})
	if err := review.UseSSH([]networkstate.SSHGrant{grant}); err != nil {
		t.Fatal(err)
	}
	if err := review.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	_ = review.Close()
	fakeSSHAgent(t, []sshagent.AgentKey{sshKeyB}, nil)
	needed, err := ProjectNetworkReviewNeeded(cfg, repo)
	if err != nil || !needed {
		t.Fatalf("review needed = %v, %v; want the re-pick question", needed, err)
	}
	again, err := ReviewProjectNetworkContext(t.Context(), cfg, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if entry := again.SSHPlan().Entries[0]; entry.Repick == nil || *entry.Repick != sshKeyB || len(again.SSHGrants()) != 1 {
		t.Fatalf("re-pick plan = %+v", entry)
	}
}
