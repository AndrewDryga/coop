package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"github.com/AndrewDryga/coop/internal/ui"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

var (
	testSSHKeyA = sshagent.AgentKey{Fingerprint: "SHA256:" + strings.Repeat("A", 43), Type: "ED25519", Comment: "andrew@mac"}
	testSSHKeyB = sshagent.AgentKey{Fingerprint: "SHA256:" + strings.Repeat("B", 43), Type: "ED25519", Comment: "new-laptop"}
)

func newHostKey(t *testing.T) ssh.PublicKey {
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

// sshFlow is one `coop approve` with box.ssh: a fake review, a fake server scan that counts its
// contacts, a known_hosts file, and scripted answers.
type sshFlow struct {
	t        *testing.T
	review   *fakeApprovalReview
	step     *sshApproval
	scans    int
	used     [][]networkstate.SSHGrant
	asked    []string
	answers  map[string]bool
	servers  map[string][]ssh.PublicKey
	knownErr error
}

func newSSHFlow(t *testing.T, plan box.SSHPlan, known []string) *sshFlow {
	t.Helper()
	f := &sshFlow{t: t, answers: map[string]bool{}, servers: map[string][]ssh.PublicKey{},
		review: &fakeApprovalReview{after: &networkstate.Approval{Posture: egress.Filtered}}}
	path := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(path, []byte(strings.Join(known, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.step = &sshApproval{plan: plan, grants: plan.Settled(),
		use: func(grants []networkstate.SSHGrant) error { f.used = append(f.used, grants); return nil },
		ask: func(prompt string) bool {
			f.asked = append(f.asked, prompt)
			for prefix, answer := range f.answers {
				if strings.HasPrefix(prompt, prefix) {
					return answer
				}
			}
			return false
		},
		scan: func(_ context.Context, host string, port int) ([]ssh.PublicKey, error) {
			f.scans++
			keys, ok := f.servers[host]
			if !ok {
				return nil, errors.New("could not read the host keys of " + host + ": connection refused")
			}
			return keys, nil
		},
		known: func() (*sshagent.KnownHosts, error) {
			if f.knownErr != nil {
				return nil, f.knownErr
			}
			return sshagent.OpenKnownHosts(path)
		},
	}
	return f
}

func (f *sshFlow) run(approve bool) (string, error) {
	var out bytes.Buffer
	err := confirmProjectApproval(context.Background(), f.review, nil, f.step, &out, func() bool { return approve })
	return out.String(), err
}

func newEntry(host string, port int, key sshagent.AgentKey) box.SSHPlanEntry {
	return box.SSHPlanEntry{Request: networkstate.SSHGrant{Host: host, Port: port}, Changed: true, Key: key, Held: true}
}

func (f *sshFlow) lastGrants() []networkstate.SSHGrant {
	f.t.Helper()
	if len(f.used) == 0 {
		return f.step.plan.Settled()
	}
	grants := slices.Clone(f.used[len(f.used)-1])
	slices.SortFunc(grants, func(a, b networkstate.SSHGrant) int { return strings.Compare(a.Address(), b.Address()) })
	return grants
}

// The review names the client key, the user and the session-wide limit before any question, and no
// server is contacted until the person says yes: the project file chose them.
func TestApproveSSHShowsTheKeyAndContactsNoServerBeforeTheYes(t *testing.T) {
	deploy := newEntry("deploy.example.com", 2222, testSSHKeyA)
	deploy.Request.User = "deploy"
	pinned := box.SSHPlanEntry{Request: networkstate.SSHGrant{Host: "github.com", Port: 22}, Key: testSSHKeyA, Held: true,
		Pinned: []string{networkstate.HostKeyLine(newHostKey(t))}}
	plan := box.SSHPlan{Entries: []box.SSHPlanEntry{deploy, pinned},
		Removed: []networkstate.SSHGrant{{Host: "old.example.com", Port: 22}}}
	var b strings.Builder
	writeSSHChange(&b, ui.Palette{}, plan)
	want := `
SSH (+ new, - removed)
  + deploy.example.com:2222 as deploy
      key  ED25519 ` + testSSHKeyA.Fingerprint + `  andrew@mac
      host keys are read from the server after you approve
    github.com:22 as any user
      key  ED25519 ` + testSSHKeyA.Fingerprint + `  andrew@mac
  - old.example.com:22 as any user

  A sign-in opens a whole session: a shell on the server and its network reach
  (ssh -D, -L, -W, ProxyJump). Every server with the same host key is covered too.
`
	if b.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", b.String(), want)
	}

	f := newSSHFlow(t, plan, nil)
	f.servers["deploy.example.com"] = []ssh.PublicKey{newHostKey(t)}
	out, err := f.run(false)
	if err == nil || f.scans != 0 || f.review.committed != 0 || len(f.asked) != 0 {
		t.Fatalf("a no scanned %d servers, asked %q, committed %d, err %v", f.scans, f.asked, f.review.committed, err)
	}
	if !strings.Contains(out, "host keys are read from the server after you approve") {
		t.Fatalf("review:\n%s", out)
	}
}

func TestApproveSSHPinsTrustedHostKeys(t *testing.T) {
	github := newEntry("github.com", 22, testSSHKeyA)
	known, fresh := newHostKey(t), newHostKey(t)
	f := newSSHFlow(t, box.SSHPlan{Entries: []box.SSHPlanEntry{github, newEntry("deploy.example.com", 2222, testSSHKeyA)}},
		[]string{knownhosts.Line([]string{"github.com"}, known)})
	f.servers["github.com"] = []ssh.PublicKey{known}
	f.servers["deploy.example.com"] = []ssh.PublicKey{fresh}
	f.answers[sshTrustPrompt] = true
	out, err := f.run(true)
	if err != nil || f.review.committed != 1 || f.scans != 2 {
		t.Fatalf("err %v, committed %d, scans %d", err, f.review.committed, f.scans)
	}
	for _, line := range []string{
		"SSH HOST KEYS\n  github.com:22\n    ✓ match your ~/.ssh/known_hosts\n    ED25519  " + ssh.FingerprintSHA256(known) + "\n",
		"  deploy.example.com:2222\n    New to your ~/.ssh/known_hosts: compare them with the fingerprints the server's owner publishes.\n    ED25519  " + ssh.FingerprintSHA256(fresh) + "\n",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("output lacks %q:\n%s", line, out)
		}
	}
	grants := f.lastGrants()
	if len(grants) != 2 || grants[0].HostKeys[0] != networkstate.HostKeyLine(fresh) || grants[1].HostKeys[0] != networkstate.HostKeyLine(known) ||
		grants[0].UseKey != testSSHKeyA.Fingerprint {
		t.Fatalf("grants = %+v", grants)
	}
	if len(f.step.unsettled) != 0 || len(approvedExcept(f.step.unsettled)) != 0 {
		t.Fatalf("unsettled = %+v", f.step.unsettled)
	}
}

// No to the trust question still approves the rest of the review, and leaves the hosts out.
func TestApproveSSHNoToTrustApprovesEverythingElse(t *testing.T) {
	carried := box.SSHPlanEntry{Request: networkstate.SSHGrant{Host: "github.com", Port: 22}, Key: testSSHKeyA, Held: true,
		Pinned: []string{networkstate.HostKeyLine(newHostKey(t))}}
	f := newSSHFlow(t, box.SSHPlan{Entries: []box.SSHPlanEntry{carried, newEntry("deploy.example.com", 2222, testSSHKeyA)}}, nil)
	f.servers["deploy.example.com"] = []ssh.PublicKey{newHostKey(t)}
	if _, err := f.run(true); err != nil || f.review.committed != 1 || len(f.used) != 0 {
		t.Fatalf("err %v, committed %d, used %+v; want the review committed as shown", err, f.review.committed, f.used)
	}
	if got := f.step.grants; len(got) != 1 || got[0].Host != "github.com" {
		t.Fatalf("stored grants = %+v; want only the host that needed no new key", got)
	}
	if got := approvedExcept(f.step.unsettled); !slices.Equal(got, []string{
		"Approved, except SSH to deploy.example.com:2222, which still needs a trusted host key. Runs stop until you approve it."}) {
		t.Fatalf("closing line = %q", got)
	}
}

// A no to the general question pins nothing and asks about no changed key, as before the questions
// were shared with coop approve --yes.
func TestApproveSSHNoToTrustAsksAboutNoChangedKey(t *testing.T) {
	old := newHostKey(t)
	f := newSSHFlow(t, box.SSHPlan{Entries: []box.SSHPlanEntry{newEntry("a.example.com", 22, testSSHKeyA), newEntry("b.example.com", 22, testSSHKeyA)}},
		[]string{knownhosts.Line([]string{"b.example.com"}, old)})
	f.servers["a.example.com"] = []ssh.PublicKey{newHostKey(t)}
	f.servers["b.example.com"] = []ssh.PublicKey{newHostKey(t)}
	f.answers["Pin the key"] = true
	if _, err := f.run(true); err != nil || f.review.committed != 1 || len(f.used) != 0 {
		t.Fatalf("err %v, committed %d, used %+v", err, f.review.committed, f.used)
	}
	if !slices.Equal(f.asked, []string{sshTrustPrompt}) || len(f.step.unsettled) != 2 {
		t.Fatalf("asked %q, unsettled %+v", f.asked, f.step.unsettled)
	}
}

// A key that differs from the person's own known_hosts is red, never covered by the general yes,
// and pinned only on its own yes.
func TestApproveSSHConflictNeedsItsOwnYes(t *testing.T) {
	for _, pinConflict := range []bool{false, true} {
		old, changed := newHostKey(t), newHostKey(t)
		entry := newEntry("deploy.example.com", 2222, testSSHKeyA)
		f := newSSHFlow(t, box.SSHPlan{Entries: []box.SSHPlanEntry{entry, newEntry("fresh.example.com", 22, testSSHKeyA)}},
			[]string{"# mine", knownhosts.Line([]string{"[deploy.example.com]:2222"}, old)})
		f.servers["deploy.example.com"] = []ssh.PublicKey{changed}
		f.servers["fresh.example.com"] = []ssh.PublicKey{newHostKey(t)}
		f.answers[sshTrustPrompt] = true
		f.answers["Pin the key that differs"] = pinConflict
		out, err := f.run(true)
		if err != nil {
			t.Fatal(err)
		}
		red := "    ED25519  " + ssh.FingerprintSHA256(changed) + "  DIFFERENT from the key in your ~/.ssh/known_hosts (" + ssh.FingerprintSHA256(old) + ", line 2)"
		if !strings.Contains(out, red) {
			t.Fatalf("conflict line missing:\n%s", out)
		}
		question := "Pin the key that differs from your known_hosts for deploy.example.com:2222? Only if its owner told you it changed."
		if !slices.Equal(f.asked, []string{sshTrustPrompt, question}) {
			t.Fatalf("asked %q", f.asked)
		}
		pinned := slices.ContainsFunc(f.lastGrants(), func(g networkstate.SSHGrant) bool { return g.Host == "deploy.example.com" })
		if pinned != pinConflict {
			t.Fatalf("answer %v pinned the conflicting key: %v (%+v)", pinConflict, pinned, f.lastGrants())
		}
		if !slices.ContainsFunc(f.lastGrants(), func(g networkstate.SSHGrant) bool { return g.Host == "fresh.example.com" }) {
			t.Fatal("the general yes did not pin the first-use host")
		}
	}
	// A conflict alone: the general question is not asked and covers nothing.
	old := newHostKey(t)
	f := newSSHFlow(t, box.SSHPlan{Entries: []box.SSHPlanEntry{newEntry("deploy.example.com", 22, testSSHKeyA)}},
		[]string{knownhosts.Line([]string{"deploy.example.com"}, old)})
	f.servers["deploy.example.com"] = []ssh.PublicKey{newHostKey(t)}
	f.answers[sshTrustPrompt] = true
	if _, err := f.run(true); err != nil || len(f.used) != 0 || len(f.asked) != 1 || strings.HasPrefix(f.asked[0], sshTrustPrompt) {
		t.Fatalf("err %v, asked %q, used %+v", err, f.asked, f.used)
	}
}

func TestApproveSSHHostKeyMustMatchTheFingerprint(t *testing.T) {
	entry := newEntry("deploy.example.com", 2222, testSSHKeyA)
	served, wanted := newHostKey(t), newHostKey(t)
	entry.Request.HostKey = ssh.FingerprintSHA256(wanted)
	f := newSSHFlow(t, box.SSHPlan{Entries: []box.SSHPlanEntry{entry}}, nil)
	f.servers["deploy.example.com"] = []ssh.PublicKey{served}
	f.answers[sshTrustPrompt] = true
	out, err := f.run(true)
	if err != nil || len(f.used) != 0 || len(f.asked) != 0 {
		t.Fatalf("err %v, asked %q, used %+v", err, f.asked, f.used)
	}
	want := "deploy.example.com:2222 did not offer a host key with fingerprint " + entry.Request.HostKey + " — check host_key in .agent/project.yaml with the server's owner"
	if !strings.Contains(out, want) {
		t.Fatalf("output lacks %q:\n%s", want, out)
	}
	// With the matching key among others, only that key is pinned.
	f.servers["deploy.example.com"] = []ssh.PublicKey{served, wanted}
	f.asked = nil
	if _, err := f.run(true); err != nil {
		t.Fatal(err)
	}
	if grants := f.lastGrants(); len(grants) != 1 || !slices.Equal(grants[0].HostKeys, []string{networkstate.HostKeyLine(wanted)}) {
		t.Fatalf("grants = %+v; want only the named key", grants)
	}
}

func TestApproveSSHUnreachableServerStaysPending(t *testing.T) {
	f := newSSHFlow(t, box.SSHPlan{Entries: []box.SSHPlanEntry{newEntry("down.example.com", 22, testSSHKeyA)}}, nil)
	out, err := f.run(true)
	if err != nil || len(f.used) != 0 || len(f.asked) != 0 || f.review.committed != 1 {
		t.Fatalf("err %v, asked %q, used %+v", err, f.asked, f.used)
	}
	if !strings.Contains(out, "could not read the host keys of down.example.com") || len(f.step.unsettled) != 1 {
		t.Fatalf("output:\n%s\nunsettled %+v", out, f.step.unsettled)
	}
	f = newSSHFlow(t, box.SSHPlan{Entries: []box.SSHPlanEntry{newEntry("github.com", 22, testSSHKeyA)}}, nil)
	f.knownErr = errors.New("line 3: bad")
	f.servers["github.com"] = []ssh.PublicKey{newHostKey(t)}
	if _, err := f.run(true); err != nil || len(f.used) != 0 || f.scans != 0 {
		t.Fatalf("an unreadable known_hosts pinned or scanned anyway: err %v, scans %d", err, f.scans)
	}
}

// The re-pick offers the agent's one key in place of an approved key it no longer holds.
func TestApproveSSHRepicksTheClientKey(t *testing.T) {
	for _, accept := range []bool{false, true} {
		entry := box.SSHPlanEntry{Request: networkstate.SSHGrant{Host: "github.com", Port: 22},
			Key: sshagent.AgentKey{Fingerprint: testSSHKeyA.Fingerprint}, Repick: &testSSHKeyB,
			Pinned: []string{networkstate.HostKeyLine(newHostKey(t))}}
		f := newSSHFlow(t, box.SSHPlan{Entries: []box.SSHPlanEntry{entry}}, nil)
		f.answers["github.com uses"] = accept
		if _, err := f.run(true); err != nil {
			t.Fatal(err)
		}
		want := "github.com uses " + testSSHKeyA.Fingerprint + ", which your SSH agent no longer holds. Use " + testSSHKeyB.Fingerprint + " (new-laptop), the one key it holds now?"
		if !slices.Equal(f.asked, []string{want}) || f.scans != 0 {
			t.Fatalf("asked %q, scans %d", f.asked, f.scans)
		}
		wantKey := testSSHKeyA.Fingerprint
		if accept {
			wantKey = testSSHKeyB.Fingerprint
		}
		if grants := f.lastGrants(); len(grants) != 1 || grants[0].UseKey != wantKey {
			t.Fatalf("accept %v: grants = %+v", accept, grants)
		}
	}
}

// A host whose key the one-key rule cannot choose is shown in red, never scanned, and stays pending.
func TestApproveSSHWithoutAChosenKeyStaysPending(t *testing.T) {
	entry := box.SSHPlanEntry{Request: networkstate.SSHGrant{Host: "github.com", Port: 22}, Changed: true,
		KeyProblem: "box.ssh github.com names no key, and your SSH agent holds 2 keys. Choose one with key: in .agent/project.yaml:"}
	f := newSSHFlow(t, box.SSHPlan{Entries: []box.SSHPlanEntry{entry}}, nil)
	f.servers["github.com"] = []ssh.PublicKey{newHostKey(t)}
	out, err := f.run(true)
	if err != nil || f.scans != 0 || len(f.used) != 0 || !strings.Contains(out, "      box.ssh github.com names no key") {
		t.Fatalf("err %v, scans %d, used %+v, output:\n%s", err, f.scans, f.used, out)
	}
	if got := approvedExcept(f.step.unsettled); !slices.Equal(got, []string{
		"Approved, except SSH to github.com:22, which needs key: in .agent/project.yaml. Runs stop until you approve it."}) {
		t.Fatalf("closing line = %q", got)
	}
}

func TestApprovedExceptNamesSeveralHosts(t *testing.T) {
	got := approvedExcept([]sshUnsettled{{"b.example.com:22", sshNeedsHostKey}, {"a.example.com:22", sshNeedsHostKey}})
	if !slices.Equal(got, []string{"Approved, except SSH to a.example.com:22 and b.example.com:22, which still need a trusted host key. Runs stop until you approve them."}) {
		t.Fatalf("got %q", got)
	}
}

// A settled grant set that cannot be applied, as when another approval landed during the questions,
// approves nothing.
func TestApproveSSHChangedApprovalApprovesNothing(t *testing.T) {
	f := newSSHFlow(t, box.SSHPlan{Entries: []box.SSHPlanEntry{newEntry("github.com", 22, testSSHKeyA)}}, nil)
	f.servers["github.com"] = []ssh.PublicKey{newHostKey(t)}
	f.answers[sshTrustPrompt] = true
	f.step.use = func([]networkstate.SSHGrant) error { return networkstate.ErrApprovalChanged }
	if _, err := f.run(true); !errors.Is(err, networkstate.ErrApprovalChanged) || f.review.committed != 0 {
		t.Fatalf("err %v, committed %d", err, f.review.committed)
	}
}

// A server first reached by IP is in known_hosts under that IP: the keys a box.ssh name resolves to
// are checked there too, so a match says so and a different key there still needs its own yes.
func TestApproveSSHChecksKnownHostsByTheNamesAddress(t *testing.T) {
	served, other := newHostKey(t), newHostKey(t)
	for name, c := range map[string]struct {
		recorded ssh.PublicKey
		shown    string
		conflict bool
	}{
		"same key":  {served, "    ✓ match your ~/.ssh/known_hosts (as 203.0.113.7)\n    ED25519  " + ssh.FingerprintSHA256(served) + "\n", false},
		"other key": {other, "DIFFERENT from the key in your ~/.ssh/known_hosts (as 203.0.113.7) (" + ssh.FingerprintSHA256(other), true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSSHFlow(t, box.SSHPlan{Entries: []box.SSHPlanEntry{newEntry("blitz2.example.com", 22, testSSHKeyA)}},
				[]string{knownhosts.Line([]string{"203.0.113.7"}, c.recorded)})
			f.step.lookup = func(_ context.Context, host string) ([]string, error) {
				if host != "blitz2.example.com" {
					t.Fatalf("looked up %q", host)
				}
				return []string{"203.0.113.7"}, nil
			}
			f.servers["blitz2.example.com"] = []ssh.PublicKey{served}
			f.answers[sshTrustPrompt] = true
			out, err := f.run(true)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out, c.shown) {
				t.Fatalf("output lacks %q:\n%s", c.shown, out)
			}
			conflictAsked := slices.ContainsFunc(f.asked, func(q string) bool { return strings.HasPrefix(q, "Pin the key that differs") })
			if conflictAsked != c.conflict {
				t.Fatalf("asked %q", f.asked)
			}
		})
	}
}
