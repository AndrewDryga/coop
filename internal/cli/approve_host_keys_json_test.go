package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// fakeSSHHosts stands in for the servers coop approve reads host keys from, by host:port, and for the
// person's known_hosts; it counts the servers contacted.
type fakeSSHHosts struct {
	keys     map[string][]ssh.PublicKey
	known    string
	knownErr error
	scans    int
}

func fakeSSHServers(t *testing.T, known ...string) *fakeSSHHosts {
	t.Helper()
	f := &fakeSSHHosts{keys: map[string][]ssh.PublicKey{}, known: filepath.Join(t.TempDir(), "known_hosts")}
	if err := os.WriteFile(f.known, []byte(strings.Join(known, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scan, knownHosts, lookup := sshScanHostKeys, sshKnownHosts, sshLookupHost
	t.Cleanup(func() { sshScanHostKeys, sshKnownHosts, sshLookupHost = scan, knownHosts, lookup })
	sshScanHostKeys = func(_ context.Context, host string, port int) ([]ssh.PublicKey, error) {
		f.scans++
		keys, ok := f.keys[fmt.Sprintf("%s:%d", host, port)]
		if !ok {
			return nil, fmt.Errorf("could not read the host keys of %s:%d: connection refused", host, port)
		}
		return keys, nil
	}
	sshKnownHosts = func() (*sshagent.KnownHosts, error) {
		if f.knownErr != nil {
			return nil, f.knownErr
		}
		return sshagent.OpenKnownHosts(f.known)
	}
	sshLookupHost = nil
	return f
}

const sshApproveProject = approveOtherRule + "  ssh:\n    - host: git.example.com\n      user: git\n      key: SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\n"

// approveHostKeysRun is coop approve --digest <digest> --host-keys.
func approveHostKeysRun(t *testing.T, a *app, digest string) (approveHostKeysJSON, int, error) {
	t.Helper()
	var code int
	var err error
	var stderr string
	stdout := captureStdout(t, func() {
		stderr = captureStderr(t, func() { code, err = a.cmdApprove([]string{"--digest", digest, "--host-keys"}) })
	})
	var doc approveHostKeysJSON
	if code == 0 {
		if stderr != "" || json.Unmarshal([]byte(stdout), &doc) != nil {
			t.Fatalf("--host-keys printed\n%s\nstderr %s", stdout, stderr)
		}
	} else if stdout != "" {
		t.Fatalf("a refused --host-keys printed\n%s", stdout)
	}
	return doc, code, err
}

func savedApproval(t *testing.T, a *app, repo string) box.NetworkAccess {
	t.Helper()
	access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo)
	if err != nil || access.Approval == nil {
		t.Fatalf("approval %+v err %v", access.Approval, err)
	}
	return access
}

// A box.ssh server's host keys are read only after the yes, so the review lists the host, with the
// key SSH to it uses, and --yes alone refuses it. No server is contacted until a digest names the review.
func TestApproveJSONListsTheSSHHostsReadAfterTheYes(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	servers := fakeSSHServers(t)
	servers.keys["git.example.com:22"] = []ssh.PublicKey{newHostKey(t)}
	a, repo := servicesProject(t, sshApproveProject, "")
	before := directoryListing(t, networkRoot(t), repo)
	doc, fields := approveJSONRun(t, a)
	want := []approveSSHAfterYesJSON{{Host: "git.example.com", Port: 22, User: "git", Key: testSSHKeyA.Fingerprint, Changed: true,
		UseKey: testSSHKeyA.Fingerprint, UseKeyDisplay: testSSHKeyA.Fingerprint + " (not in your SSH agent now)", ReadHostKeys: true}}
	if !doc.Pending || doc.NeedsTerminal != "" || fields["needs_terminal"] != nil || !reflect.DeepEqual(doc.SSHAfterYes, want) ||
		len(doc.Approve.SSH) != 0 {
		t.Fatalf("document %+v", doc)
	}
	code, out, err := approveYes(t, a, doc.Digest)
	if code != 1 || out != "" || err == nil {
		t.Fatalf("code=%d err=%v out=%s", code, err, out)
	}
	if block := usageBlock(t, err); !strings.Contains(block, "This review reads box.ssh host keys after the yes, so nothing was approved") ||
		!strings.Contains(block, "coop approve --digest "+doc.Digest+" --host-keys") {
		t.Fatalf("refusal:\n%s", block)
	}
	if _, code, err := approveHostKeysRun(t, a, strings.Repeat("0", 64)); code != 1 ||
		!strings.Contains(usageBlock(t, err), "The pending review has another digest") {
		t.Fatalf("another digest read host keys: code=%d err=%v", code, err)
	}
	if code, _, err := approveYes(t, a, strings.Repeat("0", 64), "--host-keys-digest", strings.Repeat("0", 64), "--trust-host-keys"); code != 1 ||
		!strings.Contains(usageBlock(t, err), "The pending review has another digest") {
		t.Fatalf("another digest answered: code=%d err=%v", code, err)
	}
	if servers.scans != 0 {
		t.Fatalf("%d servers contacted before a digest named the review", servers.scans)
	}
	if after := directoryListing(t, networkRoot(t), repo); after != before {
		t.Fatalf("a refused answer wrote something:\n%s\nwas\n%s", after, before)
	}
}

// The host keys are read once the digest names the review, and --yes saves the keys it was shown,
// read again, only while the servers still offer them.
func TestApproveYesSavesTheHostKeysShown(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	servers := fakeSSHServers(t)
	hostKey := newHostKey(t)
	servers.keys["git.example.com:22"] = []ssh.PublicKey{hostKey}
	a, repo := servicesProject(t, sshApproveProject, "")
	doc, _ := approveJSONRun(t, a)
	keys, code, err := approveHostKeysRun(t, a, doc.Digest)
	want := approveHostKeysJSON{Version: approveDocumentVersion, Project: doc.Project, Review: doc.Digest,
		Hosts: []approveHostKeysHostJSON{{Host: "git.example.com", Port: 22,
			Keys: []approveHostKeyJSON{{Type: "ED25519", Fingerprint: ssh.FingerprintSHA256(hostKey), Known: "new"}}}},
		Digest: keys.Digest}
	if code != 0 || err != nil || !reflect.DeepEqual(keys, want) || !validApproveDigest(keys.Digest) || servers.scans != 1 {
		t.Fatalf("code=%d err=%v scans=%d keys %+v", code, err, servers.scans, keys)
	}
	code, out, err := approveYes(t, a, doc.Digest, "--host-keys-digest", keys.Digest, "--trust-host-keys")
	if code != 0 || err != nil || out != "✓ "+netApproveApproved+"\n" || servers.scans != 2 {
		t.Fatalf("code=%d err=%v scans=%d printed\n%s", code, err, servers.scans, out)
	}
	access := savedApproval(t, a, repo)
	grant := networkstate.SSHGrant{Host: "git.example.com", Port: 22, User: "git", Key: testSSHKeyA.Fingerprint,
		UseKey: testSSHKeyA.Fingerprint, HostKeys: []string{networkstate.HostKeyLine(hostKey)}}
	if access.Pending != nil || !reflect.DeepEqual(access.Approval.SSH, []networkstate.SSHGrant{grant}) {
		t.Fatalf("saved %+v pending %v", access.Approval.SSH, access.Pending)
	}
}

// A yes covers only the keys shown: a server that offers another key, answers only now, or that the
// person's known_hosts now knows differently refuses the answer and saves nothing.
func TestApproveYesRefusesHostKeysThatDifferFromTheOnesShown(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, servers *fakeSSHHosts){
		"another key": func(t *testing.T, servers *fakeSSHHosts) {
			servers.keys["git.example.com:22"] = []ssh.PublicKey{newHostKey(t)}
		},
		"answered only now": func(t *testing.T, servers *fakeSSHHosts) {
			servers.keys["git.example.com:22"] = []ssh.PublicKey{newHostKey(t)}
		},
		"known_hosts changed": func(t *testing.T, servers *fakeSSHHosts) {
			line := knownhosts.Line([]string{"git.example.com"}, servers.keys["git.example.com:22"][0])
			if err := os.WriteFile(servers.known, []byte(line+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("SSH_AUTH_SOCK", "")
			servers := fakeSSHServers(t)
			if name != "answered only now" {
				servers.keys["git.example.com:22"] = []ssh.PublicKey{newHostKey(t)}
			}
			a, repo := servicesProject(t, sshApproveProject, "")
			doc, _ := approveJSONRun(t, a)
			keys, code, err := approveHostKeysRun(t, a, doc.Digest)
			if code != 0 || err != nil {
				t.Fatalf("code=%d err=%v", code, err)
			}
			change(t, servers)
			before := directoryListing(t, networkRoot(t), repo)
			code, out, err := approveYes(t, a, doc.Digest, "--host-keys-digest", keys.Digest, "--trust-host-keys")
			if code != 1 || out != "" || err == nil {
				t.Fatalf("code=%d err=%v out=%s", code, err, out)
			}
			if block := usageBlock(t, err); !strings.Contains(block, "The host keys differ from the ones shown, so nothing was approved") ||
				!strings.Contains(block, "coop approve --digest "+doc.Digest+" --host-keys") {
				t.Fatalf("refusal:\n%s", block)
			}
			if after := directoryListing(t, networkRoot(t), repo); after != before {
				t.Fatalf("a refused --yes wrote something:\n%s\nwas\n%s", after, before)
			}
		})
	}
}

// Without a trust answer the host stays out of the approval and the rest is saved, as after a no at a
// terminal.
func TestApproveYesLeavesAnUntrustedHostOut(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	servers := fakeSSHServers(t)
	servers.keys["git.example.com:22"] = []ssh.PublicKey{newHostKey(t)}
	a, repo := servicesProject(t, sshApproveProject, "")
	doc, _ := approveJSONRun(t, a)
	keys, _, _ := approveHostKeysRun(t, a, doc.Digest)
	code, out, err := approveYes(t, a, doc.Digest, "--host-keys-digest", keys.Digest)
	if want := "⚠ Approved, except SSH to git.example.com:22, which still needs a trusted host key. Runs stop until you approve it.\n"; code != 0 || err != nil || out != want {
		t.Fatalf("code=%d err=%v printed\n%s\nwant\n%s", code, err, out, want)
	}
	if access := savedApproval(t, a, repo); access.Pending == nil || len(access.Approval.SSH) != 0 || len(access.Approval.Envelope) != 1 {
		t.Fatalf("saved %+v pending %v", access.Approval, access.Pending)
	}
}

// A key that differs from the person's known_hosts is shown with the key it replaces, the general
// trust answer never pins it, and --trust-changed-key pins it only for a server that offered one.
func TestApproveYesTrustsAChangedHostKeyOnlyByItsAddress(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	old, served := newHostKey(t), newHostKey(t)
	servers := fakeSSHServers(t, knownhosts.Line([]string{"git.example.com"}, old))
	servers.keys["git.example.com:22"] = []ssh.PublicKey{served}
	a, repo := servicesProject(t, sshApproveProject, "")
	read := func() (approveReviewJSON, approveHostKeysJSON) {
		doc, _ := approveJSONRun(t, a)
		keys, code, err := approveHostKeysRun(t, a, doc.Digest)
		if code != 0 || err != nil {
			t.Fatalf("code=%d err=%v", code, err)
		}
		return doc, keys
	}
	doc, keys := read()
	want := []approveHostKeyJSON{{Type: "ED25519", Fingerprint: ssh.FingerprintSHA256(served), Known: "different",
		KnownFingerprint: ssh.FingerprintSHA256(old), KnownLine: 1}}
	if !reflect.DeepEqual(keys.Hosts[0].Keys, want) {
		t.Fatalf("keys %+v", keys.Hosts)
	}
	code, _, err := approveYes(t, a, doc.Digest, "--host-keys-digest", keys.Digest, "--trust-changed-key", "other.example.com:22")
	if code != 1 || !strings.Contains(usageBlock(t, err), "No host key of other.example.com:22 differs from your ~/.ssh/known_hosts") {
		t.Fatalf("code=%d err=%v", code, err)
	}
	code, out, err := approveYes(t, a, doc.Digest, "--host-keys-digest", keys.Digest, "--trust-host-keys")
	if code != 0 || err != nil || !strings.Contains(out, "SSH to git.example.com:22, which still needs a trusted host key") {
		t.Fatalf("the general answer pinned a changed key: code=%d err=%v\n%s", code, err, out)
	}
	if access := savedApproval(t, a, repo); len(access.Approval.SSH) != 0 {
		t.Fatalf("saved %+v", access.Approval.SSH)
	}
	doc, keys = read()
	code, out, err = approveYes(t, a, doc.Digest, "--host-keys-digest", keys.Digest, "--trust-changed-key", "git.example.com:22")
	if code != 0 || err != nil || out != "✓ "+netApproveApproved+"\n" {
		t.Fatalf("code=%d err=%v printed\n%s", code, err, out)
	}
	if access := savedApproval(t, a, repo); len(access.Approval.SSH) != 1 ||
		!reflect.DeepEqual(access.Approval.SSH[0].HostKeys, []string{networkstate.HostKeyLine(served)}) {
		t.Fatalf("saved %+v", access.Approval.SSH)
	}
}

// A terminal asks about a changed key only after a yes to the keys that match or are new, so
// --trust-changed-key alone is refused while another server offers such keys.
func TestApproveYesTrustsAChangedKeyOnlyAfterTheOthers(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	old, moved, fresh := newHostKey(t), newHostKey(t), newHostKey(t)
	servers := fakeSSHServers(t, knownhosts.Line([]string{"b.example.com"}, old))
	servers.keys["a.example.com:22"] = []ssh.PublicKey{fresh}
	servers.keys["b.example.com:22"] = []ssh.PublicKey{moved}
	key := "      key: " + testSSHKeyA.Fingerprint + "\n"
	a, repo := servicesProject(t, approveOtherRule+"  ssh:\n    - host: a.example.com\n"+key+"    - host: b.example.com\n"+key, "")
	doc, _ := approveJSONRun(t, a)
	keys, code, err := approveHostKeysRun(t, a, doc.Digest)
	if code != 0 || err != nil {
		t.Fatalf("code=%d err=%v", code, err)
	}
	before := directoryListing(t, networkRoot(t), repo)
	code, _, err = approveYes(t, a, doc.Digest, "--host-keys-digest", keys.Digest, "--trust-changed-key", "b.example.com:22")
	if code != 1 || !strings.Contains(usageBlock(t, err), "A changed host key is trusted only with --trust-host-keys") {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if after := directoryListing(t, networkRoot(t), repo); after != before {
		t.Fatalf("a refused --yes wrote something:\n%s\nwas\n%s", after, before)
	}
	code, out, err := approveYes(t, a, doc.Digest, "--host-keys-digest", keys.Digest, "--trust-host-keys", "--trust-changed-key", "b.example.com:22")
	if code != 0 || err != nil || out != "✓ "+netApproveApproved+"\n" {
		t.Fatalf("code=%d err=%v printed\n%s", code, err, out)
	}
	if access := savedApproval(t, a, repo); len(access.Approval.SSH) != 2 ||
		!reflect.DeepEqual(access.Approval.SSH[1].HostKeys, []string{networkstate.HostKeyLine(moved)}) {
		t.Fatalf("saved %+v", access.Approval.SSH)
	}
}

// With no known_hosts to compare them with, no server is contacted and no key can be trusted.
func TestApproveHostKeysWithoutKnownHostsTrustsNoKey(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	servers := fakeSSHServers(t)
	servers.keys["git.example.com:22"] = []ssh.PublicKey{newHostKey(t)}
	servers.knownErr = errors.New("permission denied")
	a, repo := servicesProject(t, sshApproveProject, "")
	doc, _ := approveJSONRun(t, a)
	keys, code, err := approveHostKeysRun(t, a, doc.Digest)
	if code != 0 || err != nil || servers.scans != 0 || len(keys.Hosts) != 1 || len(keys.Hosts[0].Keys) != 0 ||
		keys.KnownHostsProblem != "co:op could not read your ~/.ssh/known_hosts, so no host key can be trusted: permission denied" {
		t.Fatalf("code=%d err=%v scans=%d keys %+v", code, err, servers.scans, keys)
	}
	code, out, err := approveYes(t, a, doc.Digest, "--host-keys-digest", keys.Digest, "--trust-host-keys")
	if code != 0 || err != nil || !strings.Contains(out, "which still needs a trusted host key") || servers.scans != 0 {
		t.Fatalf("code=%d err=%v scans=%d printed\n%s", code, err, servers.scans, out)
	}
	if access := savedApproval(t, a, repo); len(access.Approval.SSH) != 0 {
		t.Fatalf("saved %+v", access.Approval.SSH)
	}
}

// serveTestSSHAgent serves an SSH agent that holds one new key, and returns its fingerprint.
func serveTestSSHAgent(t *testing.T, comment string) string {
	t.Helper()
	sockDir, err := os.MkdirTemp("/tmp", "coop-approve-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	keyring := agent.NewKeyring()
	public, held, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := keyring.Add(agent.AddedKey{PrivateKey: held, Comment: comment}); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(sockDir, "agent.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() { _ = agent.ServeAgent(keyring, conn); _ = conn.Close() }()
		}
	}()
	t.Setenv("SSH_AUTH_SOCK", listener.Addr().String())
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	return ssh.FingerprintSHA256(key)
}

// An approved client key the SSH agent no longer holds, with one other key in it, is offered in the
// review: --use-agent-key takes the offer for that host, and only a host offered one.
func TestApproveYesUsesTheAgentKeyOnlyWhenAsked(t *testing.T) {
	fingerprint := serveTestSSHAgent(t, "new-laptop")
	servers := fakeSSHServers(t)
	a, repo := servicesProject(t, "box:\n  ssh:\n    - host: git.example.com\n", "")
	store, err := networkstate.Open(networkRoot(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	pinned := []string{networkstate.HostKeyLine(newHostKey(t))}
	gone := []networkstate.SSHGrant{{Host: "git.example.com", Port: 22, UseKey: testSSHKeyA.Fingerprint, HostKeys: pinned}}
	review, err := store.ReviewApproval(repo, egress.Filtered, nil, nil, nil, nil, gone)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Approve(t.Context(), repo, egress.Filtered, nil, nil, nil, nil, gone, review.Digest); err != nil {
		t.Fatal(err)
	}
	// No answer keeps the approved key, as a no at a terminal does, and saves the review.
	doc, _ := approveJSONRun(t, a)
	if code, out, err := approveYes(t, a, doc.Digest); code != 0 || err != nil {
		t.Fatalf("code=%d err=%v printed\n%s", code, err, out)
	}
	if access := savedApproval(t, a, repo); len(access.Approval.SSH) != 1 || access.Approval.SSH[0].UseKey != testSSHKeyA.Fingerprint {
		t.Fatalf("saved %+v", access.Approval.SSH)
	}
	doc, _ = approveJSONRun(t, a)
	want := []approveSSHAfterYesJSON{{Host: "git.example.com", Port: 22, UseKey: testSSHKeyA.Fingerprint,
		UseKeyDisplay: testSSHKeyA.Fingerprint + " (not in your SSH agent now)", AgentKey: fingerprint,
		AgentKeyDisplay: "ED25519 " + fingerprint + "  new-laptop"}}
	if !doc.Pending || doc.NeedsTerminal != "" || !reflect.DeepEqual(doc.SSHAfterYes, want) {
		t.Fatalf("document %+v", doc.SSHAfterYes)
	}
	if _, code, err := approveHostKeysRun(t, a, doc.Digest); code != 1 || !strings.Contains(usageBlock(t, err), "This review reads no host keys") {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if code, _, err := approveYes(t, a, doc.Digest, "--use-agent-key", "other.example.com:22"); code != 1 ||
		!strings.Contains(usageBlock(t, err), "The review offers no other client key for SSH to other.example.com:22") {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if code, out, err := approveYes(t, a, doc.Digest, "--use-agent-key", "git.example.com:22"); code != 0 || err != nil {
		t.Fatalf("code=%d err=%v printed\n%s", code, err, out)
	}
	access := savedApproval(t, a, repo)
	if len(access.Approval.SSH) != 1 || access.Approval.SSH[0].UseKey != fingerprint || !reflect.DeepEqual(access.Approval.SSH[0].HostKeys, pinned) {
		t.Fatalf("saved %+v", access.Approval.SSH)
	}
	if servers.scans != 0 {
		t.Fatalf("%d servers contacted for a client key", servers.scans)
	}
}

// The review's digest covers each box.ssh host asked about after the yes, so a project file edited
// after the review cannot send the yes to another server or user.
func TestApproveDigestCoversTheSSHHostsAskedAfterTheYes(t *testing.T) {
	base := func() approveReviewJSON {
		return approveReviewJSON{Project: "/src/shop", Pending: true, Approve: &approveAccessJSON{Mode: egress.Filtered, Rules: []egress.Rule{}},
			SSHAfterYes: []approveSSHAfterYesJSON{{Host: "git.example.com", Port: 22, User: "git", UseKey: testSSHKeyA.Fingerprint,
				UseKeyDisplay: testSSHKeyA.Fingerprint, ReadHostKeys: true}}}
	}
	digest := approveReviewDigest(base())
	for name, change := range map[string]func(*approveSSHAfterYesJSON){
		"host":      func(h *approveSSHAfterYesJSON) { h.Host = "evil.example.com" },
		"port":      func(h *approveSSHAfterYesJSON) { h.Port = 2222 },
		"user":      func(h *approveSSHAfterYesJSON) { h.User = "root" },
		"key":       func(h *approveSSHAfterYesJSON) { h.Key = testSSHKeyA.Fingerprint },
		"host key":  func(h *approveSSHAfterYesJSON) { h.HostKey = "SHA256:" + strings.Repeat("C", 43) },
		"use key":   func(h *approveSSHAfterYesJSON) { h.UseKey = testSSHKeyB.Fingerprint },
		"read":      func(h *approveSSHAfterYesJSON) { h.ReadHostKeys = false },
		"agent key": func(h *approveSSHAfterYesJSON) { h.AgentKey = testSSHKeyB.Fingerprint },
	} {
		doc := base()
		change(&doc.SSHAfterYes[0])
		if approveReviewDigest(doc) == digest {
			t.Errorf("%s: the digest did not change", name)
		}
	}
	doc := base()
	doc.SSHAfterYes = nil
	if approveReviewDigest(doc) == digest {
		t.Error("the digest does not cover the hosts asked about after the yes")
	}
}

// The host keys digest covers what a trust answer pins: each server's key fingerprints and how they
// compare with known_hosts, under the review's digest. Words that only explain do not move it.
func TestApproveHostKeysDigestCoversWhatATrustPins(t *testing.T) {
	base := func() approveHostKeysJSON {
		return approveHostKeysJSON{Version: approveDocumentVersion, Project: "/src/shop", Review: strings.Repeat("a", 64),
			Hosts: []approveHostKeysHostJSON{{Host: "git.example.com", Port: 22,
				Keys: []approveHostKeyJSON{{Type: "ED25519", Fingerprint: "SHA256:one", Known: "new"}}}}}
	}
	digest := approveHostKeysDigest(base())
	for name, change := range map[string]func(*approveHostKeysJSON){
		"review":      func(d *approveHostKeysJSON) { d.Review = strings.Repeat("b", 64) },
		"host":        func(d *approveHostKeysJSON) { d.Hosts[0].Host = "evil.example.com" },
		"port":        func(d *approveHostKeysJSON) { d.Hosts[0].Port = 2222 },
		"fingerprint": func(d *approveHostKeysJSON) { d.Hosts[0].Keys[0].Fingerprint = "SHA256:two" },
		"known":       func(d *approveHostKeysJSON) { d.Hosts[0].Keys[0].Known = "different" },
		"another key": func(d *approveHostKeysJSON) {
			d.Hosts[0].Keys = append(d.Hosts[0].Keys, approveHostKeyJSON{Type: "RSA", Fingerprint: "SHA256:two", Known: "new"})
		},
		"no keys": func(d *approveHostKeysJSON) { d.Hosts[0].Keys, d.Hosts[0].Problem = []approveHostKeyJSON{}, "refused" },
	} {
		doc := base()
		change(&doc)
		if approveHostKeysDigest(doc) == digest {
			t.Errorf("%s: the digest did not change", name)
		}
	}
	for name, change := range map[string]func(*approveHostKeysJSON){
		"problem words": func(d *approveHostKeysJSON) { d.Hosts[0].Problem = "timed out" },
		"via":           func(d *approveHostKeysJSON) { d.Hosts[0].Keys[0].Via = "192.0.2.1" },
		"known line":    func(d *approveHostKeysJSON) { d.Hosts[0].Keys[0].KnownLine = 3 },
	} {
		doc := base()
		change(&doc)
		if approveHostKeysDigest(doc) != digest {
			t.Errorf("%s: the digest moved, though a trust answer pins nothing of it", name)
		}
	}
}

// Each SSH answer goes with the command it answers.
func TestApproveSSHAnswersNeedTheirCommand(t *testing.T) {
	digest := strings.Repeat("a", 64)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--host-keys"}, "--digest"},
		{[]string{"--digest", digest, "--host-keys", "--yes"}, `Cannot combine "--host-keys" and "--yes"`},
		{[]string{"--digest", digest, "--yes", "--trust-host-keys"}, "--host-keys-digest"},
		{[]string{"--digest", digest, "--yes", "--trust-changed-key", "git.example.com:22"}, "--host-keys-digest"},
		{[]string{"--digest", digest, "--host-keys", "--use-agent-key", "git.example.com:22"}, "--yes"},
		{[]string{"--digest", digest, "--host-keys", "--host-keys-digest", digest}, "--yes"},
		{[]string{"--digest", digest, "--yes", "--host-keys-digest", "abc"}, "64 lowercase hexadecimal characters"},
		{[]string{"--digest", digest, "--yes", "--host-keys-digest", digest, "--host-keys-digest", digest}, "--host-keys-digest"},
	} {
		code, err := (&app{}).cmdApprove(tc.args)
		if code != 2 || err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("coop approve %q: code=%d err=%v; want a usage refusal naming %s", tc.args, code, err, tc.want)
		}
	}
}
