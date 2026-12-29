package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"github.com/AndrewDryga/coop/internal/ui"
)

type fakeApprovalReview struct {
	before, after *networkstate.Approval
	pending       *networkstate.PendingApproval
	committed     int
	commitErr     error
	discarded     int
}

func (f *fakeApprovalReview) Before() *networkstate.Approval { return f.before }
func (f *fakeApprovalReview) After() *networkstate.Approval  { return f.after }
func (f *fakeApprovalReview) Pending() *networkstate.PendingApproval {
	return f.pending
}
func (f *fakeApprovalReview) Commit(context.Context) error  { f.committed++; return f.commitErr }
func (f *fakeApprovalReview) Discard(context.Context) error { f.discarded++; return nil }

func approvalRule(domain string) egress.Rule {
	return egress.Rule{To: egress.Destination{Domain: domain}, Protocol: "tls", Ports: []int{443}}
}

// The review is one stable diff under two uppercase sections: the access mode,
// then every rule marked as it is — unchanged, new or removed — with one legend
// for the markers and no label column. Its exact bytes, with color off, are the
// approved transcript: the markers and the legend carry the meaning alone.
func TestApprovalReviewIsOneStableDiff(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	review := &fakeApprovalReview{
		before: &networkstate.Approval{Posture: egress.Filtered, Envelope: []egress.Rule{approvalRule("github.com"), approvalRule("registry.npmjs.org")}},
		after:  &networkstate.Approval{Posture: egress.Filtered, Envelope: []egress.Rule{approvalRule("github.com"), approvalRule("api.example.com")}}}
	var out bytes.Buffer
	if err := confirmProjectApproval(context.Background(), review, nil, nil, &out, func() bool { return true }); err != nil {
		t.Fatalf("confirmNetApproval: %v", err)
	}
	assertApprovedOutput(t, "21m-net-approve-review", out.String())
	if review.committed != 1 {
		t.Errorf("committed %d times, want 1", review.committed)
	}
	if netApprovePrompt != "Approve this access for new runs and running editor sessions?" ||
		netApproveApproved != "Approved for new runs and running editor sessions" {
		t.Errorf("the question and the answer no longer name everything an approval applies to: %q / %q", netApprovePrompt, netApproveApproved)
	}
	for _, unwanted := range []string{"Remember", "remembered", "(unchanged)", "websites", "Egress", "/private/tmp/project"} {
		if strings.Contains(out.String(), unwanted) {
			t.Errorf("approval review still says %q:\n%s", unwanted, out.String())
		}
	}
}

// A mode change is the same review with a before/after pair under NETWORK
// ACCESS, in the shared mode words.
func TestApprovalReviewShowsTheModeChange(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	review := &fakeApprovalReview{
		before: &networkstate.Approval{Posture: egress.None},
		after:  &networkstate.Approval{Posture: egress.Filtered, Envelope: []egress.Rule{approvalRule("docs.example.com")}}}
	var out bytes.Buffer
	if err := confirmProjectApproval(context.Background(), review, nil, nil, &out, func() bool { return true }); err != nil {
		t.Fatalf("confirmNetApproval: %v", err)
	}
	assertApprovedOutput(t, "21n-net-approve-mode-change", out.String())
}

func TestApprovalReviewExplainsIdentityOnlyReapproval(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	for name, cause := range map[string]string{
		"older approval":  "This project's network access was approved by an older co:op.",
		"replaced folder": "This project folder was replaced after its network access was approved.",
	} {
		t.Run(name, func(t *testing.T) {
			approved := &networkstate.Approval{Posture: egress.Filtered, Envelope: []egress.Rule{approvalRule("docs.example.com")}}
			review := &fakeApprovalReview{before: approved, after: approved, pending: &networkstate.PendingApproval{Cause: cause}}
			var out bytes.Buffer
			if err := confirmProjectApproval(context.Background(), review, nil, nil, &out, func() bool { return true }); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"Why approval is needed:", cause, "NETWORK RULES\n    docs.example.com:443 · TLS\n"} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("identity-only review lacks %q:\n%s", want, out.String())
				}
			}
		})
	}
}

// Additions expand access, so they are yellow; removals are dim; nothing new is
// ever green. The markers carry the same meaning uncolored.
func TestApprovalReviewColorsAdditionsYellowNeverGreen(t *testing.T) {
	review := &fakeApprovalReview{
		before: &networkstate.Approval{Posture: egress.Filtered, Envelope: []egress.Rule{approvalRule("old.example")}},
		after:  &networkstate.Approval{Posture: egress.Filtered, Envelope: []egress.Rule{approvalRule("new.example")}}}
	var b bytes.Buffer
	writeNetAccessChange(&b, ui.Colored(), review.before, review.after.Posture, review.after.Envelope)
	text := b.String()
	if !strings.Contains(text, "\x1b[33m  + new.example:443 · TLS\x1b[0m\n") {
		t.Errorf("the addition is not the yellow row:\n%q", text)
	}
	if !strings.Contains(text, "\x1b[2m  - old.example:443 · TLS\x1b[0m\n") {
		t.Errorf("the removal is not a dim row:\n%q", text)
	}
	if !strings.Contains(text, "NETWORK RULES\x1b[0m\x1b[0m \x1b[2m(+ new, - removed)\x1b[0m\n") {
		t.Errorf("the legend is not a dim hint after the heading:\n%q", text)
	}
	if strings.Contains(text, "\x1b[32m") {
		t.Errorf("a review colored something green:\n%q", text)
	}
}

// The mode is always the shared description, and an unrestricted request earns
// its red warning whether or not the mode itself changed.
func TestApprovalReviewExplainsTheModeInHumanWords(t *testing.T) {
	addressRule := egress.Rule{To: egress.Destination{CIDR: "93.184.216.34/32"}, Protocol: "tcp", Ports: []int{5432}}
	filtered := &networkstate.Approval{Posture: egress.Filtered, Envelope: []egress.Rule{approvalRule("github.com")}}
	for name, tc := range map[string]struct {
		before *networkstate.Approval
		after  *networkstate.Approval
		want   []string
		absent []string
	}{
		"first approval": {after: &networkstate.Approval{Posture: egress.Filtered, Envelope: []egress.Rule{approvalRule("github.com")}},
			want: []string{"NETWORK ACCESS\n  Filtered: only approved network traffic is allowed.\n", "NETWORK RULES (+ new)\n  + github.com:443 · TLS\n"}},
		"escalation to open": {before: filtered, after: &networkstate.Approval{Posture: egress.Open},
			want: []string{"  - Filtered: only approved network traffic is allowed.\n  + Unrestricted: nothing is blocked.\n",
				netOpenWarning + "\n", "NETWORK RULES (- removed)\n  - github.com:443 · TLS\n"}},
		"offline": {before: filtered, after: &networkstate.Approval{Posture: egress.None},
			want: []string{"  - Filtered: only approved network traffic is allowed.\n  + Offline: network access is blocked.\n"}},
		"open unchanged": {before: &networkstate.Approval{Posture: egress.Open}, after: &networkstate.Approval{Posture: egress.Open},
			want:   []string{"NETWORK ACCESS\n  Unrestricted: nothing is blocked.\n", netOpenWarning},
			absent: []string{"NETWORK RULES"}},
		// A new rule for an address says what it allows: no name is checked.
		"address rule": {before: filtered, after: &networkstate.Approval{Posture: egress.Filtered, Envelope: []egress.Rule{approvalRule("github.com"), addressRule}},
			want: []string{"  + 93.184.216.34:5432 · TCP\n  " + netAddressRuleNote + "\n"}},
		"address range": {after: &networkstate.Approval{Posture: egress.Filtered, Envelope: []egress.Rule{{To: egress.Destination{CIDR: "93.184.216.0/24"}, Protocol: "udp", Ports: []int{5000}}}},
			want: []string{netAddressRuleNote}},
		"address rule kept": {before: &networkstate.Approval{Posture: egress.Filtered, Envelope: []egress.Rule{addressRule}},
			after:  &networkstate.Approval{Posture: egress.Filtered, Envelope: []egress.Rule{addressRule, approvalRule("github.com")}},
			absent: []string{netAddressRuleNote}},
		"service rule": {after: &networkstate.Approval{Posture: egress.Filtered, Envelope: []egress.Rule{{To: egress.Destination{Service: "db"}, Protocol: "tcp", Ports: []int{5432}}}},
			want: []string{"  + service db:5432 · TCP\n"}, absent: []string{netAddressRuleNote}},
		"name rule": {after: &networkstate.Approval{Posture: egress.Filtered, Envelope: []egress.Rule{approvalRule("github.com")}},
			absent: []string{netAddressRuleNote}},
	} {
		t.Run(name, func(t *testing.T) {
			var b bytes.Buffer
			writeNetAccessChange(&b, ui.Palette{}, tc.before, tc.after.Posture, tc.after.Envelope)
			for _, want := range tc.want {
				if !strings.Contains(b.String(), want) {
					t.Errorf("review is missing %q:\n%s", want, b.String())
				}
			}
			for _, absent := range append(tc.absent, "open is", "none is", "filtered (", "(unchanged)", "websites") {
				if strings.Contains(b.String(), absent) {
					t.Errorf("review says %q:\n%s", absent, b.String())
				}
			}
		})
	}
}

// The review must be shown BEFORE the question, and a "no" must change
// nothing: a human who declines has decided, not deferred.
func TestApprovalCancelledLeavesNothingBehind(t *testing.T) {
	review := &fakeApprovalReview{after: &networkstate.Approval{Posture: egress.Filtered, Envelope: []egress.Rule{approvalRule("new.example")}}}
	var out bytes.Buffer
	err := confirmProjectApproval(context.Background(), review, nil, nil, &out, func() bool {
		if out.Len() == 0 {
			t.Error("the confirmation was asked before the review was shown")
		}
		return false
	})
	if err == nil || !strings.Contains(err.Error(), "cancelled — nothing was approved") {
		t.Fatalf("cancelled approval = %v", err)
	}
	if review.committed != 0 {
		t.Error("a declined approval was committed")
	}
	if review.discarded != 1 {
		t.Errorf("a declined review discarded its pending marker %d times, want once", review.discarded)
	}
}

func TestApprovalContextCancellationCannotCommitAnAnswer(t *testing.T) {
	review := &fakeApprovalReview{after: &networkstate.Approval{Posture: egress.Filtered}}
	ctx, cancel := context.WithCancel(context.Background())
	err := confirmProjectApproval(ctx, review, nil, nil, &bytes.Buffer{}, func() bool {
		cancel()
		return true
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled approval = %v, want context cancellation", err)
	}
	if review.committed != 0 {
		t.Fatal("approval committed after its context was cancelled")
	}
}

func TestApprovalRefusesAnEmptyReview(t *testing.T) {
	err := confirmProjectApproval(context.Background(), &fakeApprovalReview{}, nil, nil, &bytes.Buffer{}, func() bool { return true })
	if err == nil {
		t.Fatal("a review with nothing to approve was confirmed")
	}
}

func TestApprovalSurfacesACommitFailure(t *testing.T) {
	review := &fakeApprovalReview{after: &networkstate.Approval{Posture: egress.Filtered},
		commitErr: errors.New("network approval changed after review")}
	err := confirmProjectApproval(context.Background(), review, nil, nil, &bytes.Buffer{}, func() bool { return true })
	if err == nil || !strings.Contains(err.Error(), "changed after review") {
		t.Fatalf("commit failure = %v", err)
	}
}

// There is no --mode: the mode comes from .agent/project.yaml and nowhere else.
func TestApproveRejectsUnrelatedFlags(t *testing.T) {
	a := &app{}
	for _, args := range [][]string{{"--mode", "open"}, {"--mode=none"}, {"--yes"}, {"extra"}} {
		if code, err := a.cmdApprove(args); code != 2 || err == nil {
			t.Errorf("cmdApprove(%q) = (%d, %v), want a usage error", args, code, err)
		}
	}
	if code, err := a.cmdApprove([]string{"--case-exposure", "--case-exposure"}); code != 2 || err == nil {
		t.Fatalf("repeated flag = %d, %v", code, err)
	}
	// Without a terminal, --case-exposure is TestApproveCaseExposureWithoutATerminal's and
	// TestApproveCaseExposureWithNothingToApproveSaysSo's: it reads the project, which this app has none of.
	if code, err := a.dispatch([]string{"approve", "extra"}); code != 2 || err == nil {
		t.Errorf("dispatch coop approve extra = (%d, %v), want a usage error", code, err)
	}
}

func TestApproveDoesNotRequestCaseExposure(t *testing.T) {
	for _, networkChange := range []bool{false, true} {
		t.Run(fmt.Sprint(networkChange), func(t *testing.T) {
			netHostFixture(t)
			state := filepath.Join(t.TempDir(), "private-state")
			t.Setenv(box.ServiceStateRootEnv, state)
			repo := netFixtureProject(t)
			if err := os.WriteFile(filepath.Join(repo, "credentials.json"), []byte("inert"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(repo, "CREDENTIALS.JSON")); err != nil {
				t.Skip("requires a disk that folds case")
			}
			if networkChange {
				if err := os.Mkdir(filepath.Join(repo, ".agent"), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(repo, ".agent/project.yaml"), []byte("box:\n  egress: open\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			a := &app{cfg: &config.Config{RepoOverride: repo}}
			confirmations := 0
			var code int
			var err error
			out := captureStderr(t, func() {
				code, err = a.approveProject(t.Context(), repo, false, func(string) bool {
					confirmations++
					return true
				})
			})
			if code != 0 || err != nil || (confirmations == 1) != networkChange || confirmations > 1 || strings.Contains(out, "FILE ACCESS") {
				t.Fatalf("network change %t: code=%d err=%v confirmations=%d output=%s", networkChange, code, err, confirmations, out)
			}
			if pending := box.UnapprovedCaseExposures(repo, []string{"credentials.json"}); len(pending) != 1 {
				t.Fatal("ordinary approval granted file exposure")
			}
			for _, path := range []string{filepath.Join(state, "case-exposure-approvals"), filepath.Join(repo, ".coop-service-approval")} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("ordinary approval touched file authority %s: %v", path, err)
				}
			}
		})
	}
}

func TestMountFallbackRemedyRequiresExplicitCaseApproval(t *testing.T) {
	for _, who := range []string{"the box", "your services"} {
		_, _, fix := uncoveredSpellingsBlock([]string{"credentials.json"}, who, "a service")
		if !strings.Contains(fix, "coop approve --case-exposure") {
			t.Fatal(fix)
		}
	}
}

func TestApproveExplicitCaseExposure(t *testing.T) {
	netHostFixture(t)
	state := t.TempDir()
	t.Setenv(box.ServiceStateRootEnv, state)
	repo := netFixtureProject(t)
	if err := os.WriteFile(filepath.Join(repo, "credentials.json"), []byte("inert"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, "CREDENTIALS.JSON")); err != nil {
		t.Skip("requires a disk that folds case")
	}
	a := &app{cfg: &config.Config{RepoOverride: repo}}
	for _, accept := range []bool{false, true} {
		var code int
		var err error
		confirmations := 0
		out := captureStderr(t, func() {
			code, err = a.approveProject(t.Context(), repo, true, func(prompt string) bool {
				confirmations++
				if !strings.Contains(prompt, "using mount protection") {
					t.Error(prompt)
				}
				return accept
			})
		})
		if (code == 0 && err == nil) != accept || confirmations != 1 || !strings.Contains(out, "FILE ACCESS WITH MOUNT PROTECTION") {
			t.Fatalf("accepted=%t: %d, %v, confirmations=%d, output=%s", accept, code, err, confirmations, out)
		}
		if pending := box.UnapprovedCaseExposures(repo, []string{"credentials.json"}); (len(pending) == 0) != accept {
			t.Fatalf("accepted=%t: pending=%v", accept, pending)
		}
	}
	files, err := filepath.Glob(filepath.Join(state, "case-exposure-approvals", "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("approval files: %v, %v", files, err)
	}
	before, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "production-secret.pem"), []byte("inert"), 0600); err != nil {
		t.Fatal(err)
	}
	captureStderr(t, func() {
		if code, err := a.approveProject(t.Context(), repo, false, func(string) bool {
			t.Error("ordinary approval asked for exposure")
			return false
		}); code != 0 || err != nil {
			t.Fatalf("ordinary approval: %d, %v", code, err)
		}
	})
	after, err := os.ReadFile(files[0])
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("saved approval changed: %v", err)
	}
	if pending := box.UnapprovedCaseExposures(repo, []string{"credentials.json", "production-secret.pem"}); len(pending) != 1 || pending[0] != "production-secret.pem" {
		t.Fatal(pending)
	}
}

func TestApproveDoesNotInspectMountPolicy(t *testing.T) {
	netHostFixture(t)
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	repo := netFixtureProject(t)
	if err := os.Symlink(t.TempDir(), filepath.Join(repo, ".coopignore")); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: &config.Config{RepoOverride: repo}}
	captureStderr(t, func() {
		if code, err := a.approveProject(t.Context(), repo, false, func(string) bool {
			t.Error("ordinary approval asked for exposure")
			return false
		}); code != 0 || err != nil {
			t.Fatalf("ordinary approval inspected mount policy: %d, %v", code, err)
		}
		if code, err := a.approveProject(t.Context(), repo, true, func(string) bool {
			t.Error("invalid policy was offered for approval")
			return true
		}); code != 1 || err == nil {
			t.Fatalf("explicit review accepted invalid mount policy: %d, %v", code, err)
		}
	})
}

// With nothing to approve and no box stuck on service rules, coop approve says its one line. Asking for
// nothing, it writes nothing and succeeds.
func TestApproveWithNothingToApproveSaysSo(t *testing.T) {
	for name, test := range map[string]struct {
		project, compose string
		approved         bool // a person approved the file first
		configure        func(*config.Config)
	}{
		"no services":            {project: "box:\n  egress: filtered\n"},
		"service rules approved": {project: approveServiceRule, compose: approveCompose, approved: true},
		"box.network: false":     {project: "box:\n  network: false\n", compose: approveCompose},
		"COOP_NETWORK off":       {compose: approveCompose, configure: func(c *config.Config) { c.Network = false }},
		"open":                   {project: "box:\n  egress: open\n", compose: approveCompose, approved: true},
		"offline":                {project: "box:\n  egress: offline\n", compose: approveCompose},
		"open on this host":      {compose: approveCompose, configure: func(c *config.Config) { c.SetEgress("open") }},
		"offline on this host":   {compose: approveCompose, configure: func(c *config.Config) { c.SetEgress(string(egress.None)) }},
	} {
		t.Run(name, func(t *testing.T) {
			a, repo := servicesProject(t, test.project, test.compose)
			if test.configure != nil {
				test.configure(a.cfg)
			}
			if test.approved {
				captureStderr(t, func() {
					if code, err := a.approveProject(t.Context(), repo, false, func(string) bool { return true }); code != 0 || err != nil {
						t.Fatalf("first approval: %d, %v", code, err)
					}
				})
			}
			root, err := box.NetworkStatePath()
			if err != nil {
				t.Fatal(err)
			}
			before := directoryListing(t, root, repo)
			var code int
			out := captureStderr(t, func() {
				code, err = a.approveProject(t.Context(), repo, false, func(string) bool {
					t.Error("nothing to approve, but it asked")
					return false
				})
			})
			if code != 0 || err != nil {
				t.Fatalf("code=%d err=%v, want it to exit 0", code, err)
			}
			// Nothing to approve, then what the standing approval allows (here at most service rules).
			if rest, ok := strings.CutPrefix(out, netApproveUnchanged+"\n"); !ok || rest != "" && !strings.HasPrefix(rest, "\nAPPROVED NETWORK RULES\n  service db:5432 · TCP\n") {
				t.Errorf("printed\n%s", out)
			}
			if after := directoryListing(t, root, repo); after != before {
				t.Errorf("a no-op wrote something:\n%s\nwas\n%s", after, before)
			}
		})
	}
}

const (
	approveCompose     = "services:\n  db:\n    image: postgres:18\n    expose: [\"5432\"]\n"
	approveServiceRule = "box:\n  egress_rules:\n    - to: {service: \"db\"}\n      protocol: tcp\n      ports: [5432]\n"
	approveOtherRule   = "box:\n  egress_rules:\n    - to: {domain: docs.example.com}\n      protocol: tls\n      ports: [443]\n"
	approveWithHistory = "# Why this project looks like this.\nbox:\n  # Reach the docs.\n  egress_rules:\n    - to: {domain: docs.example.com} # for the guide\n      protocol: tls\n      ports: [443]\n\n  # Limits.\n  memory: 4g\n"
)

// runApprove answers every question it hears, returning those questions and what was printed.
func runApprove(t *testing.T, a *app, repo string, answer func(string) bool) (code int, asked []string, out string, err error) {
	t.Helper()
	out = captureStderr(t, func() {
		code, err = a.approveProject(t.Context(), repo, false, func(prompt string) bool {
			asked = append(asked, prompt)
			return answer(prompt)
		})
	})
	return code, asked, out, err
}

// A box stuck on missing service rules: one yes shows them, writes them where the file's own layout
// keeps them, keeps the file's comments and order, and approves them so the box can start. Each
// service's definition is saved with them, so a later edit asks again.
func TestApproveAddsTheServiceRulesItShowed(t *testing.T) {
	a, repo := servicesProject(t, "", "services:\n  db:\n    image: postgres:18\n    expose: [\"5432\"]\n  api:\n    image: example/api:1\n    expose: [\"3000\", \"9229\"]\n")
	code, asked, out, err := runApprove(t, a, repo, func(string) bool { return true })
	if code != 0 || err != nil || len(asked) != 1 || asked[0] != serviceRulesPrompt {
		t.Fatalf("code=%d err=%v asked=%q out=%s", code, err, asked, out)
	}
	const want = "⚠ This project's box cannot start because filtered boxes reach project services only through approved network rules\n\n" +
		"  co:op can add rules for these services to .agent/project.yaml and approve them:\n" +
		"    api  TCP 3000, 9229\n" +
		"    db   TCP 5432\n\n" +
		"✓ " + serviceRulesApproved + "\n"
	if out != want {
		t.Errorf("printed\n%s\nwant\n%s", out, want)
	}
	if refusal, err := box.ProjectServicesRefusal(t.Context(), a.cfg, repo); err != nil || refusal != nil {
		t.Fatalf("the box is still refused: %v, %v", refusal, err)
	}
	access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo)
	if err != nil || access.Pending != nil || access.Approval == nil || len(access.Approval.Services) != 2 {
		t.Fatalf("approval = %+v, %v; want it saved with both digests", access.Approval, err)
	}
	// Nothing left to say.
	if code, asked, out, err = runApprove(t, a, repo, func(string) bool { return false }); code != 0 || err != nil || len(asked) != 0 || out != netApproveUnchanged+"\n\nAPPROVED NETWORK RULES\n  service api:3000,9229 · TCP\n  service db:5432 · TCP\n" {
		t.Fatalf("again: code=%d err=%v asked=%q out=%s", code, err, asked, out)
	}
	// Approval saved the definition, so changing it asks again.
	if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"), []byte("services:\n  db:\n    image: postgres:19\n    expose: [\"5432\"]\n  api:\n    image: example/api:1\n    expose: [\"3000\", \"9229\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if access, err = box.ProjectNetworkAccess(t.Context(), a.cfg, repo); err != nil || access.Pending == nil {
		t.Fatalf("an edited service did not ask again: %+v, %v", access.Pending, err)
	}
}

// Comments and order survive, and rules already approved stay approved beside the new ones.
func TestApproveKeepsTheFileItAddsRulesTo(t *testing.T) {
	a, repo := servicesProject(t, approveWithHistory, approveCompose)
	code, asked, out, err := runApprove(t, a, repo, func(string) bool { return true })
	if code != 0 || err != nil || len(asked) != 2 || asked[0] != netApprovePrompt || asked[1] != serviceRulesPrompt {
		t.Fatalf("a pending rule and missing service rules are two questions: code=%d err=%v asked=%q out=%s", code, err, asked, out)
	}
	const want = "# Why this project looks like this.\nbox:\n  # Reach the docs.\n  egress_rules:\n    - to: {domain: docs.example.com} # for the guide\n      protocol: tls\n      ports: [443]\n" +
		"    - to: {service: \"db\"}\n      protocol: tcp\n      ports: [5432]\n\n  # Limits.\n  memory: 4g\n"
	if got, _ := os.ReadFile(filepath.Join(repo, ".agent", "project.yaml")); string(got) != want {
		t.Errorf("project.yaml =\n%s\nwant\n%s", got, want)
	}
	access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo)
	if err != nil || access.Pending != nil || access.Approval == nil || len(access.Approval.Envelope) != 2 {
		t.Fatalf("approval = %+v, %v", access.Approval, err)
	}
}

// No changes nothing, exits 0, and says what stays blocked. The default answer is no.
func TestApproveDecliningServiceRulesChangesNothing(t *testing.T) {
	a, repo := servicesProject(t, approveOtherRule, approveCompose)
	code, _, _, err := runApprove(t, a, repo, func(prompt string) bool { return prompt == netApprovePrompt })
	if code != 0 || err != nil {
		t.Fatalf("declining the rules after approving the domain: %d, %v", code, err)
	}
	root, err := box.NetworkStatePath()
	if err != nil {
		t.Fatal(err)
	}
	before := directoryListing(t, root, repo)
	code, asked, out, err := runApprove(t, a, repo, func(string) bool { return false })
	if code != 0 || err != nil || len(asked) != 1 {
		t.Fatalf("code=%d err=%v asked=%q", code, err, asked)
	}
	for _, line := range []string{"cannot start because", "db", "Nothing changed. This project's box stays blocked", "box.network: false"} {
		if !strings.Contains(out, line) {
			t.Errorf("no %q in\n%s", line, out)
		}
	}
	if strings.Contains(out, netApproveUnchanged) || !strings.HasPrefix(out, "⚠ This project's box cannot start") {
		t.Errorf("it does not lead with the problem:\n%s", out)
	}
	if after := directoryListing(t, root, repo); after != before {
		t.Errorf("a no wrote something:\n%s\nwas\n%s", after, before)
	}
}

// Rules the file already asks for are the real question, so declining them ends it: nothing more is
// offered on top of an answer of no.
func TestApproveDecliningThePendingRulesOffersNothing(t *testing.T) {
	a, repo := servicesProject(t, approveServiceRule, approveCompose)
	code, asked, out, err := runApprove(t, a, repo, func(string) bool { return false })
	if code != 1 || err == nil || len(asked) != 1 || asked[0] != netApprovePrompt || strings.Contains(out, "cannot start") {
		t.Fatalf("code=%d err=%v asked=%q out=%s", code, err, asked, out)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, ".agent", "project.yaml")); string(got) != approveServiceRule {
		t.Errorf("project.yaml changed:\n%s", got)
	}
}

// A network no filtered box joins has no rules to offer, so it says what to change and asks nothing.
func TestApproveWithOnlyAServicesNetworkOffersNothing(t *testing.T) {
	a, repo := servicesProject(t, "", "")
	a.cfg.ServicesNet = "shared"
	code, asked, out, err := runApprove(t, a, repo, func(string) bool { return true })
	if code != 0 || err != nil || len(asked) != 0 {
		t.Fatalf("code=%d err=%v asked=%q", code, err, asked)
	}
	const want = "⚠ This project's box cannot start because a filtered box does not join the network COOP_SERVICES_NET names\n\n" +
		"  Unset COOP_SERVICES_NET, or set box.network: false in .agent/project.yaml\n"
	if out != want {
		t.Errorf("printed\n%s\nwant\n%s", out, want)
	}
	if _, err := os.Stat(filepath.Join(repo, ".agent", "project.yaml")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("it wrote a project file: %v", err)
	}
}

// A service's required dependency is pinned with it, and a yes still approves. Its definition is part of
// what was reviewed, so editing only the dependency during the question stops the approval.
func TestApproveCoversAServiceDependency(t *testing.T) {
	const compose = "services:\n  api:\n    image: example/api:1\n    expose: [\"3000\"]\n    depends_on: [db]\n  db:\n    image: postgres:18\n"
	a, repo := servicesProject(t, "", compose)
	code, asked, out, err := runApprove(t, a, repo, func(string) bool { return true })
	if code != 0 || err != nil || len(asked) != 1 {
		t.Fatalf("code=%d err=%v asked=%q out=%s", code, err, asked, out)
	}
	access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo)
	if err != nil || access.Pending != nil || access.Approval == nil || len(access.Approval.Services) != 2 {
		t.Fatalf("approval = %+v, %v; want the dependency's digest saved too", access.Approval, err)
	}

	a, repo = servicesProject(t, "", compose)
	code, _, _, err = runApprove(t, a, repo, func(string) bool {
		edited := strings.Replace(compose, "postgres:18", "example/other:1", 1)
		if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"), []byte(edited), 0o600); err != nil {
			t.Fatal(err)
		}
		return true
	})
	if code != 1 || err == nil || !strings.Contains(err.Error(), "nothing was approved") {
		t.Fatalf("code=%d err=%v", code, err)
	}
}

// A port Coop cannot tell is never guessed: that service stays the person's, shown as a rule to finish.
func TestApproveNeverGuessesAPort(t *testing.T) {
	a, repo := servicesProject(t, "", servicesCompose)
	code, asked, out, err := runApprove(t, a, repo, func(string) bool { return true })
	if code != 0 || err != nil || len(asked) != 1 {
		t.Fatalf("code=%d err=%v asked=%q out=%s", code, err, asked, out)
	}
	if !strings.Contains(out, "co:op cannot tell these services' ports") || !strings.Contains(out, "{service: \"web\"}") || !strings.Contains(out, "<port>") {
		t.Errorf("web's rule is not left to the person:\n%s", out)
	}
	got, err := os.ReadFile(filepath.Join(repo, ".agent", "project.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), "{service: \"web\"}") || !strings.Contains(string(got), "{service: \"db\"}") {
		t.Errorf("project.yaml =\n%s\nwant only db", got)
	}

	// With no port it can tell, there is nothing to offer, so it asks nothing and writes nothing.
	a, repo = servicesProject(t, "", "services:\n  web:\n    image: nginx:1\n")
	root, err := box.NetworkStatePath()
	if err != nil {
		t.Fatal(err)
	}
	before := directoryListing(t, root, repo)
	code, asked, out, err = runApprove(t, a, repo, func(string) bool { return true })
	if code != 0 || err != nil || len(asked) != 0 {
		t.Fatalf("code=%d err=%v asked=%q", code, err, asked)
	}
	if !strings.Contains(out, "<port>") || !strings.Contains(out, "box.network: false") || strings.Contains(out, "offers to add") || strings.Contains(out, netApproveUnchanged) {
		t.Errorf("printed\n%s", out)
	}
	if after := directoryListing(t, root, repo); after != before {
		t.Errorf("it wrote something:\n%s\nwas\n%s", after, before)
	}
}

// The file a yes writes to is one a box can edit while the question waits. The person saw only the
// rules on screen and the services as they were, so anything else stops the approval, named.
func TestApproveDoesNotCarryALaterEditAlong(t *testing.T) {
	for name, test := range map[string]struct {
		file, body, changed string
	}{
		"another rule":       {"project.yaml", approveOtherRule, "box.egress_rules"},
		"another definition": {"compose.yml", "services:\n  db:\n    image: example/other:1\n    expose: [\"5432\"]\n", `Compose service "db"`},
		"another port":       {"project.yaml", "box:\n  egress_rules:\n    - to: {service: \"db\"}\n      protocol: tcp\n      ports: [22]\n", "box.egress_rules"},
		"a secret":           {"project.yaml", "box:\n  secrets:\n    GH_TOKEN:\n      - GET https://api.github.com/user\n", "box.secrets"},
	} {
		t.Run(name, func(t *testing.T) {
			a, repo := servicesProject(t, "", approveCompose)
			code, _, _, err := runApprove(t, a, repo, func(string) bool {
				if err := os.WriteFile(filepath.Join(repo, ".agent", test.file), []byte(test.body), 0o600); err != nil {
					t.Fatal(err)
				}
				return true
			})
			if code != 1 || err == nil || !strings.HasPrefix(usageBlock(t, err), "\n✗ "+test.changed+" changed after that question, so nothing was approved\n") {
				t.Fatalf("code=%d err=%v", code, err)
			}
			access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo)
			if err != nil || access.Approval != nil || access.Pending == nil {
				t.Fatalf("approval=%+v pending=%v err=%v, want nothing approved", access.Approval, access.Pending, err)
			}
		})
	}
}

// A yes to the service rules saves box.secrets and box.ssh with them, and that question shows neither:
// it covers them only as they were approved. An edit to either while it waits stops the approval, names
// what changed, and keeps the approval as it was; with no edit the rules are saved beside them.
func TestApproveServiceRulesNeverSaveASecretsOrSSHEdit(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	const secretsBlock = "  secrets:\n    GH_TOKEN:\n      - GET https://api.github.com/user\n"
	sshBlock := "  ssh:\n    - host: git.example.com\n      user: deploy\n      key: " + testSSHKeyA.Fingerprint + "\n"
	wider := strings.Replace(secretsBlock, "      - GET", "      - POST https://api.github.com/gists\n      - GET", 1)
	anyUser := strings.Replace(sshBlock, "      user: deploy\n", "", 1)
	for name, test := range map[string]struct {
		edit    string // project.yaml during the question, "" for no edit
		gone    string // a file the question's wait removes, "" for none
		changed string // what the refusal names, "" when the yes saves
	}{
		"unchanged":  {},
		"secrets":    {edit: "box:\n" + wider + sshBlock, changed: "box.secrets"},
		"ssh":        {edit: "box:\n" + secretsBlock + anyUser, changed: "box.ssh"},
		"both":       {edit: "box:\n" + wider + anyUser, changed: "box.secrets and box.ssh"},
		"no secrets": {edit: "box:\n" + sshBlock, changed: "box.secrets"},
		// As after git clean -x: approving now would move the approval to a new marker, which a review
		// explains and this question does not.
		"marker": {gone: networkstate.ProjectApprovalMarker, changed: networkstate.ProjectApprovalMarker},
	} {
		t.Run(name, func(t *testing.T) {
			a, repo := servicesProject(t, "box:\n"+secretsBlock+sshBlock, approveCompose)
			secrets := project.Secrets{"GH_TOKEN": {Requests: []string{"GET https://api.github.com/user"}}}
			grant := networkstate.SSHGrant{Host: "git.example.com", Port: 22, User: "deploy", Key: testSSHKeyA.Fingerprint,
				UseKey: testSSHKeyA.Fingerprint, HostKeys: []string{networkstate.HostKeyLine(newHostKey(t))}}
			store, err := networkstate.Open(networkRoot(t), nil)
			if err != nil {
				t.Fatal(err)
			}
			review, err := store.ReviewApproval(repo, egress.Filtered, nil, nil, nil, secrets, []networkstate.SSHGrant{grant})
			if err == nil {
				err = store.Approve(t.Context(), repo, egress.Filtered, nil, nil, nil, secrets, []networkstate.SSHGrant{grant}, review.Digest)
			}
			if err = errors.Join(err, store.Close()); err != nil {
				t.Fatal(err)
			}
			approved, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo)
			if err != nil || approved.Pending != nil || approved.Approval == nil {
				t.Fatalf("the fixture is not approved: %+v, %v", approved.Pending, err)
			}

			code, asked, out, err := runApprove(t, a, repo, func(string) bool {
				if test.edit != "" {
					writeProjectFile(t, repo, test.edit)
				}
				if test.gone != "" {
					if err := os.Remove(filepath.Join(repo, test.gone)); err != nil {
						t.Fatal(err)
					}
				}
				return true
			})
			if len(asked) != 1 || asked[0] != serviceRulesPrompt {
				t.Fatalf("asked %q, want only the service rules\n%s", asked, out)
			}
			access, accessErr := box.ProjectNetworkAccess(t.Context(), a.cfg, repo)
			if accessErr != nil || access.Approval == nil {
				t.Fatalf("approval %+v, %v", access.Approval, accessErr)
			}
			if test.changed == "" {
				if code != 0 || err != nil || access.Pending != nil || len(access.Approval.Envelope) != 1 ||
					!reflect.DeepEqual(access.Approval.Secrets, approved.Approval.Secrets) || !reflect.DeepEqual(access.Approval.SSH, approved.Approval.SSH) {
					t.Fatalf("code=%d err=%v pending=%v saved %+v", code, err, access.Pending, access.Approval)
				}
				return
			}
			want := "\n✗ " + test.changed + " changed after that question, so nothing was approved\n\n" +
				"      The rules co:op added stay in .agent/project.yaml.\n\n" +
				"  Review it: coop approve\n"
			if code != 1 || err == nil || usageBlock(t, err) != want {
				t.Fatalf("code=%d err=%v, want\n%s", code, err, want)
			}
			if !reflect.DeepEqual(access.Approval, approved.Approval) || access.Pending == nil {
				t.Fatalf("saved %+v pending %v, want the approval as it was", access.Approval, access.Pending)
			}
			if file, _ := os.ReadFile(filepath.Join(repo, ".agent", "project.yaml")); !strings.Contains(string(file), "{service: \"db\"}") {
				t.Errorf("the added rule is not in project.yaml:\n%s", file)
			}
		})
	}
}

// An approval whose yes left a box.ssh host out (it names no key) is still the approval the service rules
// start from: that host's grant is in neither, so the offer saves, and the host stays pending.
func TestApproveServiceRulesAfterAnSSHHostWasLeftOut(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	a, repo := servicesProject(t, approveOtherRule+"  ssh:\n    - host: git.example.com\n", approveCompose)
	code, asked, out, err := runApprove(t, a, repo, func(string) bool { return true })
	if code != 0 || err != nil || len(asked) != 2 || asked[0] != netApprovePrompt || asked[1] != serviceRulesPrompt ||
		!strings.Contains(out, "✓ "+serviceRulesApproved) {
		t.Fatalf("code=%d err=%v asked=%q out=%s", code, err, asked, out)
	}
	access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo)
	if err != nil || access.Approval == nil || len(access.Approval.Envelope) != 2 || len(access.Approval.SSH) != 0 ||
		access.Pending == nil || !strings.Contains(access.Pending.Reason, "SSH") {
		t.Fatalf("saved %+v pending %+v err %v", access.Approval, access.Pending, err)
	}
}

// With no terminal it decides nothing. It shows the rules and the box.network: false choice only when
// they are the whole problem, and fails, since nothing got settled. With nothing to settle it says so
// and succeeds, as at a terminal.
func TestApproveWithoutATerminal(t *testing.T) {
	a, repo := servicesProject(t, "", approveCompose)
	root, err := box.NetworkStatePath()
	if err != nil {
		t.Fatal(err)
	}
	before := directoryListing(t, root, repo)
	code, err := a.cmdApprove(nil)
	if code != 1 || err == nil {
		t.Fatalf("code=%d err=%v", code, err)
	}
	for _, line := range []string{"{service: \"db\"}", "ports: [5432]", "box.network: false", "coop approve"} {
		if !strings.Contains(err.Error(), line) {
			t.Errorf("no %q in\n%v", line, err)
		}
	}
	if after := directoryListing(t, root, repo); after != before {
		t.Errorf("it wrote something:\n%s\nwas\n%s", after, before)
	}
	// With no file access to ask about, --case-exposure leaves the services refusal as the answer.
	if code, err := a.cmdApprove([]string{"--case-exposure"}); code != 1 || err == nil || !strings.Contains(err.Error(), "box.network: false") {
		t.Errorf("--case-exposure: code=%d err=%v", code, err)
	}
	// A real question stays a refusal, with nothing to act on until a person sees the review.
	const onlyTerminal = "needs your confirmation in a terminal"
	a, repo = servicesProject(t, approveOtherRule, approveCompose)
	if code, err := a.cmdApprove(nil); code != 1 || err == nil || !strings.Contains(usageBlock(t, err), onlyTerminal) ||
		!strings.Contains(usageBlock(t, err), "From a program: coop approve --json\n") {
		t.Errorf("pending: code=%d err=%v", code, err)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, ".agent", "project.yaml")); string(got) != approveOtherRule {
		t.Errorf("project.yaml changed:\n%s", got)
	}
	// Nothing to approve needs no terminal to say so.
	for args, want := range map[string]string{
		"":                netApproveUnchanged + "\n",
		"--case-exposure": netApproveUnchanged + "\n" + netCaseExposureSettled(nil) + "\n",
	} {
		a, repo = servicesProject(t, "box:\n  egress: filtered\n", "")
		root, err := box.NetworkStatePath()
		if err != nil {
			t.Fatal(err)
		}
		before := directoryListing(t, root, repo)
		var code int
		out := captureStderr(t, func() { code, err = a.cmdApprove(strings.Fields(args)) })
		if code != 0 || err != nil || out != want {
			t.Errorf("nothing to approve %q: code=%d err=%v printed\n%s\nwant\n%s", args, code, err, out, want)
		}
		if after := directoryListing(t, root, repo); after != before {
			t.Errorf("nothing to approve %q wrote something:\n%s\nwas\n%s", args, after, before)
		}
	}
}

// File access waiting for a person stays a terminal question with no terminal, and writes nothing.
// Once approved, the same command answers that it already is.
func TestApproveCaseExposureWithoutATerminal(t *testing.T) {
	netHostFixture(t)
	state := t.TempDir()
	t.Setenv(box.ServiceStateRootEnv, state)
	repo := netFixtureProject(t)
	if err := os.WriteFile(filepath.Join(repo, "credentials.json"), []byte("inert"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, "CREDENTIALS.JSON")); err != nil {
		t.Skip("requires a disk that folds case")
	}
	a := &app{cfg: &config.Config{RepoOverride: repo}}
	before := directoryListing(t, state, repo)
	if code, err := a.cmdApprove([]string{"--case-exposure"}); code != 1 || err == nil || !strings.Contains(usageBlock(t, err), "needs your confirmation in a terminal") ||
		!strings.Contains(usageBlock(t, err), "From a program: coop approve --case-exposure --json\n") {
		t.Fatalf("pending file access: code=%d err=%v", code, err)
	}
	if after := directoryListing(t, state, repo); after != before {
		t.Fatalf("it wrote something:\n%s\nwas\n%s", after, before)
	}
	captureStderr(t, func() {
		if code, err := a.approveProject(t.Context(), repo, true, func(string) bool { return true }); code != 0 || err != nil {
			t.Fatalf("approving at a terminal: %d, %v", code, err)
		}
	})
	var code int
	var err error
	out := captureStderr(t, func() { code, err = a.cmdApprove([]string{"--case-exposure"}) })
	if want := netApproveUnchanged + "\n" + netCaseExposureSettled([]string{"credentials.json"}) + "\n"; code != 0 || err != nil || out != want {
		t.Fatalf("approved file access: code=%d err=%v printed\n%s\nwant\n%s", code, err, out, want)
	}
}

// Asked about case exposure with none to approve, approve answers about it too, not only about the
// network access nobody changed.
func TestApproveCaseExposureWithNothingToApproveSaysSo(t *testing.T) {
	a, repo := servicesProject(t, "box:\n  egress: filtered\n", "")
	var code int
	var err error
	out := captureStderr(t, func() {
		code, err = a.approveProject(t.Context(), repo, true, func(string) bool {
			t.Error("nothing to approve, but it asked")
			return false
		})
	})
	if want := netApproveUnchanged + "\nNo hidden file can be read under another letter case, so no file access needs approval.\n"; code != 0 || err != nil || out != want {
		t.Fatalf("code=%d err=%v printed\n%s\nwant\n%s", code, err, out, want)
	}
	if got := netCaseExposureSettled([]string{"credentials.json"}); got != "The hidden files that can be read under another letter case are already approved." {
		t.Errorf("already approved: %q", got)
	}
}

// coop net shows the blocker every filtered launch would hit: services with no approved rules, with
// the rules to add, as the launch and coop approve say it.
func TestNetShowsTheServicesBlocker(t *testing.T) {
	a, _ := servicesProject(t, "", "services:\n  db:\n    image: postgres:18\n    expose: [\"5432\"]\n  worker:\n    image: example/worker:1\n")
	var code int
	var err error
	out := captureStdout(t, func() { code, err = a.cmdNetAccess() })
	const want = "By default, new runs reach only your agent's provider and approved traffic.\n\n" +
		"⚠ This project's box cannot start because filtered boxes reach project services only through approved network rules\n\n" +
		"  Ask for each service it uses under box.egress_rules in .agent/project.yaml:\n" +
		"    - to: {service: \"db\"}\n      protocol: tcp\n      ports: [5432]\n" +
		"    - to: {service: \"worker\"}\n      protocol: tcp\n      ports: [<port>]\n" +
		"  Replace <port> with the port the service listens on.\n" +
		"  Then review it: coop approve\n" +
		"  Or run coop approve in a terminal, which offers to add them for you.\n" +
		"  To start without project services, set box.network: false.\n\n" +
		"For more details see:\n  coop help net\n"
	if code != 0 || err != nil || out != want {
		t.Fatalf("code=%d err=%v printed\n%s\nwant\n%s", code, err, out, want)
	}
	// With the services off, nothing stands in the way.
	a, _ = servicesProject(t, "box:\n  network: false\n", approveCompose)
	out = captureStdout(t, func() { code, err = a.cmdNetAccess() })
	if code != 0 || err != nil || strings.Contains(out, "⚠") {
		t.Fatalf("code=%d err=%v printed\n%s", code, err, out)
	}
}

// A request coop approve refuses gets approve's reason and the edit in coop net, where a request it
// would review gets the review.
func TestNetNamesWhatApproveWouldRefuse(t *testing.T) {
	a, _ := servicesProject(t, "box:\n  egress_rules:\n    - to: {provider: claude}\n", "")
	var code int
	var err error
	out := captureStdout(t, func() { code, err = a.cmdNetAccess() })
	const want = "⚠ New runs cannot start\n\n" +
		"      The network settings in .agent/project.yaml cannot be approved: this release has no optional provider features to approve — an agent's core endpoints are allowed automatically, so drop the provider rule.\n\n" +
		"  Access:\n  + claude provider access  requested\n\n" +
		"  Change .agent/project.yaml, then review it: coop approve\n"
	if code != 0 || err != nil || out != want {
		t.Fatalf("code=%d err=%v printed\n%s\nwant\n%s", code, err, out, want)
	}
	a, _ = servicesProject(t, approveOtherRule, "")
	out = captureStdout(t, func() { code, err = a.cmdNetAccess() })
	if code != 0 || err != nil || !strings.HasPrefix(out, "⚠ "+netPendingHeadline) || !strings.HasSuffix(out, "\n  "+netPendingReview+"\n") {
		t.Fatalf("a reviewable request: code=%d err=%v printed\n%s", code, err, out)
	}
}

// A marker written in place, as `printf junk > .coop-network-approval` does, overwrites Coop's private
// anchor through the hard link. The approval then admits nothing, and one coop approve at a terminal
// settles it, as does coop net forget and approving again.
func TestApproveAndForgetRecoverAnOverwrittenMarker(t *testing.T) {
	for _, recover := range []string{"approve", "forget"} {
		t.Run(recover, func(t *testing.T) {
			a, repo := servicesProject(t, approveOtherRule, "")
			if code, _, out, err := runApprove(t, a, repo, func(string) bool { return true }); code != 0 || err != nil {
				t.Fatalf("first approval: code=%d err=%v out=%s", code, err, out)
			}
			// os.WriteFile truncates the existing file, so it writes through the link like a redirect.
			if err := os.WriteFile(filepath.Join(repo, networkstate.ProjectApprovalMarker), []byte("junk\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo); err != nil || access.Pending == nil {
				t.Fatalf("the overwritten marker still counts: pending=%v err=%v", access.Pending, err)
			}
			if recover == "forget" {
				review, err := box.ReviewProjectNetworkForget(repo)
				if err != nil {
					t.Fatal(err)
				}
				err = confirmNetForget(t.Context(), review, &bytes.Buffer{}, func() bool { return true })
				if err := errors.Join(err, review.Close()); err != nil {
					t.Fatalf("forget: %v", err)
				}
			}
			code, asked, out, err := runApprove(t, a, repo, func(string) bool { return true })
			if code != 0 || err != nil || len(asked) != 1 {
				t.Fatalf("approving again: code=%d err=%v asked=%q out=%s", code, err, asked, out)
			}
			if access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo); err != nil || access.Pending != nil || access.Approval == nil {
				t.Fatalf("after approving again: approval=%v pending=%v err=%v", access.Approval, access.Pending, err)
			}
		})
	}
}

// A project file that does not parse is a failure to look, never a project with nothing wrong.
func TestApproveReportsAProjectItCannotRead(t *testing.T) {
	a, repo := servicesProject(t, "box: [\n", "services:\n  db:\n    image: postgres:18\n")
	if refusal, err := box.ProjectServicesRefusal(t.Context(), a.cfg, repo); err == nil || refusal != nil {
		t.Fatalf("refused=%t err=%v, want a failure to look", refusal != nil, err)
	}
	var code int
	var err error
	out := captureStderr(t, func() {
		code, err = a.approveProject(t.Context(), repo, false, func(string) bool {
			t.Error("it asked about a file it could not read")
			return false
		})
	})
	if code != 1 || err == nil || strings.Contains(out, netApproveUnchanged) {
		t.Fatalf("code=%d err=%v out=%s", code, err, out)
	}
}

// servicesProject is a project with these .agent files, on a host with no network state yet, and the app
// that serves it, with services on as they are by default.
func servicesProject(t *testing.T, projectFile, compose string) (*app, string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := netFixtureProject(t)
	if err := os.Mkdir(filepath.Join(repo, ".agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	for file, body := range map[string]string{"project.yaml": projectFile, "compose.yml": compose} {
		if body == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(repo, ".agent", file), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return &app{cfg: &config.Config{ConfigDir: t.TempDir(), RepoOverride: repo, Network: true}}, repo
}

// directoryListing names everything under these folders, with each file's size and time, so that a test
// can see a command wrote nothing. A folder that does not exist lists as empty.
func directoryListing(t *testing.T, roots ...string) string {
	t.Helper()
	var b strings.Builder
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			fmt.Fprintf(&b, "%s %d %s\n", path, info.Size(), info.ModTime())
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return b.String()
}

// A change that was saved but could not reach running editor sessions is still the success a person
// confirmed: it gets its ✓ and one caution, exits 0, and only a real failure exits 1.
func TestNetChangeSavedButUntoldIsASuccessWithACaution(t *testing.T) {
	var code int
	var err error
	out := captureStderr(t, func() {
		code, err = reportNetChange(fmt.Errorf("%w (disk full)", networkstate.ErrSessionsNotTold), netApproveApproved)
	})
	if code != 0 || err != nil || !strings.Contains(out, netApproveApproved) || !strings.Contains(out, netSessionsNotTold) || strings.Contains(out, "disk full") {
		t.Fatalf("an untold change = (%d, %v), printed %q; want the ✓, one caution and no cause", code, err, out)
	}
	failure := errors.New("the request changed while you were reviewing it")
	out = captureStderr(t, func() { code, err = reportNetChange(failure, netApproveApproved) })
	if code != 1 || !errors.Is(err, failure) || strings.Contains(out, netApproveApproved) {
		t.Fatalf("a failed change = (%d, %v), printed %q; want exit 1 and no success line", code, err, out)
	}
}

func TestApprovalIncludesCaseOnlyAccessAndFreezesPaths(t *testing.T) {
	for _, networkChange := range []bool{false, true} {
		t.Run(fmt.Sprint(networkChange), func(t *testing.T) {
			t.Setenv(box.ServiceStateRootEnv, t.TempDir())
			repo := t.TempDir()
			file := filepath.Join(repo, "credentials.json")
			if err := os.WriteFile(file, []byte("inert"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(repo, "CREDENTIALS.JSON")); err != nil {
				t.Skip("requires a disk that folds case")
			}
			cases, err := box.ReviewCaseExposure(t.Context(), nil, repo)
			if err != nil {
				t.Fatal(err)
			}
			network := &fakeApprovalReview{}
			if networkChange {
				network.after = &networkstate.Approval{Posture: egress.Filtered}
			}
			var out bytes.Buffer
			err = confirmProjectApproval(t.Context(), network, cases, nil, &out, func() bool { return false })
			if err == nil || len(box.UnapprovedCaseExposures(repo, []string{"credentials.json"})) != 1 {
				t.Fatal("declined approval persisted")
			}
			out.Reset()
			err = confirmProjectApproval(t.Context(), network, cases, nil, &out, func() bool {
				if err := os.WriteFile(filepath.Join(repo, "production-secret.pem"), []byte("inert"), 0600); err != nil {
					t.Fatal(err)
				}
				return true
			})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), "FILE ACCESS WITH MOUNT PROTECTION") || !strings.Contains(out.String(), "credentials.json") ||
				!strings.Contains(out.String(), "eBPF protection keeps them hidden without this approval.") {
				t.Fatal(out.String())
			}
			if (network.committed == 1) != networkChange {
				t.Fatalf("network commits=%d", network.committed)
			}
			pending := box.UnapprovedCaseExposures(repo, []string{"credentials.json", "production-secret.pem"})
			if len(pending) != 1 || pending[0] != "production-secret.pem" {
				t.Fatal(pending)
			}
		})
	}
}

func TestApprovalFileFailureDoesNotPublishNetworkOrReportSuccess(t *testing.T) {
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "credentials.json"), []byte("inert"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, "CREDENTIALS.JSON")); err != nil {
		t.Skip("requires a disk that folds case")
	}
	cases, err := box.ReviewCaseExposure(t.Context(), nil, repo)
	if err != nil {
		t.Fatal(err)
	}
	network := &fakeApprovalReview{after: &networkstate.Approval{Posture: egress.Filtered}, commitErr: networkstate.ErrSessionsNotTold}
	err = confirmProjectApproval(t.Context(), network, cases, nil, &bytes.Buffer{}, func() bool {
		if err := os.Remove(filepath.Join(repo, ".coop-service-approval")); err != nil {
			t.Fatal(err)
		}
		return true
	})
	if err == nil || network.committed != 0 || errors.Is(err, networkstate.ErrSessionsNotTold) {
		t.Fatalf("failed file approval: network commits=%d err=%v", network.committed, err)
	}
}

func TestApproveIndividualHiddenFile(t *testing.T) {
	for _, args := range [][]string{{"--share-file"}, {"--share-file", ".config", "--yes"}, {"--share-file", ".config", "--json"}, {"--share-file", ".config", "--unshare-file", ".other"}, {"--unshare-file=.config", "--yes"}, {"--yes", "--share-file=.config"}} {
		var refusal *ui.UsageError
		if code, err := (&app{}).cmdApprove(args); code != 2 || !errors.As(err, &refusal) || strings.Contains(err.Error(), ".config") {
			t.Errorf("expected usage refusal without the private path for %q (%d, %v)", args, code, err)
		}
	}
	repo, git := gitrepo.New(t)
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".local\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".local"), []byte("host"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", ".gitignore")
	for _, tc := range []struct{ accept, share, hidden bool }{{false, true, true}, {true, true, false}, {true, false, true}} {
		code, err := approveIgnoredFile(t.Context(), repo, ".local", tc.share, func(prompt string) bool {
			if !strings.Contains(prompt, repo) || !strings.Contains(prompt, ".local") {
				t.Fatal(prompt)
			}
			return tc.accept
		})
		if code != 0 || err != nil {
			t.Fatalf("share %v: %d, %v", tc, code, err)
		}
		mounts, err := box.ComputeMounts(repo, "/workspace")
		if err != nil {
			t.Fatal(err)
		}
		hidden := false
		for _, m := range mounts {
			if m.Target == "/workspace/.local" && m.Kind == box.Decoy {
				hidden = true
			}
		}
		if hidden != tc.hidden {
			t.Fatalf("share %v, hidden %v", tc, hidden)
		}
	}
}

// A tracked file that a secret name hides is approved by its content: at a terminal by a yes, from a
// program by the digest coop approve --json shows for it, and by nothing else.
func TestApproveTrackedHiddenFileByItsContent(t *testing.T) {
	repo, git := gitrepo.New(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	const name = "trust/list.pem"
	write := func(body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(repo, "trust"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("-----BEGIN PRIVATE KEY-----\n")
	git("add", ".")
	// A file that is only staged is in no commit a person made, and a box can write the index.
	if code, err := approveSharedFile(t.Context(), repo, name, "", true, false, func(string) bool { t.Error("asked about a staged file"); return true }); code != 1 || err == nil || !strings.Contains(err.Error(), "last commit") {
		t.Fatalf("a staged file: %d, %v; want a refusal that names the last commit", code, err)
	}
	git("commit", "-qm", "list")
	row := func() approveHiddenFileJSON {
		t.Helper()
		files, _, err := box.TrackedHiddenFiles(t.Context(), repo)
		if err != nil || len(files) != 1 {
			t.Fatalf("files = %+v, %v", files, err)
		}
		return hiddenFilesDocument(files)[0]
	}
	var asked []string
	answer := func(yes bool) func(string) bool {
		return func(prompt string) bool { asked = append(asked, prompt); return yes }
	}
	if code, err := approveSharedFile(t.Context(), repo, name, "", true, false, answer(false)); code != 0 || err != nil || row().Approved {
		t.Fatalf("declined: %d, %v, %+v", code, err, row())
	}
	if len(asked) != 1 || !strings.Contains(asked[0], "It is a private key or another secret.") || !strings.Contains(asked[0], name) {
		t.Fatalf("question = %q, want the path and the private key named", asked)
	}
	shown := row().Digest
	if code, err := approveSharedFile(t.Context(), repo, name, shown, true, false, nil); code != 1 || err == nil || !strings.Contains(err.Error(), "--secret") || row().Approved {
		t.Fatalf("a private key without --secret: %d, %v, %+v", code, err, row())
	}
	if code, err := approveSharedFile(t.Context(), repo, name, shown, true, true, nil); code != 0 || err != nil || !row().Approved || !row().Secret {
		t.Fatalf("a private key with --secret: %d, %v, %+v", code, err, row())
	}
	if code, err := approveSharedFile(t.Context(), repo, name, shown, false, false, nil); code != 0 || err != nil || row().Approved {
		t.Fatalf("withdrawn: %d, %v, %+v", code, err, row())
	}
	write("public\n")
	if code, err := approveSharedFile(t.Context(), repo, name, shown, true, false, nil); code != 1 || !errors.Is(err, box.ErrHiddenFileChanged) || row().Approved {
		t.Fatalf("an old digest: %d, %v, %+v", code, err, row())
	}
	if code, err := approveSharedFile(t.Context(), repo, name, row().Digest, true, false, nil); code != 0 || err != nil || !row().Approved || row().PrivateKey {
		t.Fatalf("the shown digest: %d, %v, %+v", code, err, row())
	}
	if code, err := approveChangedFiles(t.Context(), repo, answer(true)); code != 0 || err != nil || len(asked) != 1 {
		t.Fatalf("nothing changed, yet it asked: %d, %v, %q", code, err, asked)
	}
	write("next\n")
	a := &app{cfg: &config.Config{RepoOverride: repo}}
	reviews, err := a.reviewProjectDependencies(t.Context(), repo)
	if err != nil || !slices.Equal(reviews.pending(), []string{"hidden_files"}) || !row().Changed || row().Approved {
		t.Fatalf("after a change: waits %q, %v, %+v", reviews.pending(), err, row())
	}
	if code, err := approveChangedFiles(t.Context(), repo, answer(true)); code != 0 || err != nil || len(asked) != 2 || !row().Approved {
		t.Fatalf("coop approve about the change: %d, %v, %q, %+v", code, err, asked, row())
	}
	if code, err := approveSharedFile(t.Context(), repo, name, shown, false, false, nil); code != 1 || !row().Approved {
		t.Fatalf("withdrawn by a digest nobody showed: %d, %v", code, err)
	}
	if code, err := approveSharedFile(t.Context(), repo, name, row().Digest, false, false, nil); code != 0 || err != nil || row().Approved || row().Changed {
		t.Fatalf("withdrawn: %d, %v, %+v", code, err, row())
	}
	// A damaged record approves nothing and is named; --unshare-file starts a new one.
	if code, err := approveSharedFile(t.Context(), repo, name, row().Digest, true, false, nil); code != 0 || err != nil {
		t.Fatalf("approved again: %d, %v", code, err)
	}
	records, err := filepath.Glob(filepath.Join(os.Getenv(box.ServiceStateRootEnv), "tracked-file-approvals", "*.json"))
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %q, %v", records, err)
	}
	if err := os.WriteFile(records[0], []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	var doc approveReviewJSON
	out := captureStdout(t, func() {
		if code, err := a.approveJSON(repo, false); code != 0 || err != nil {
			t.Errorf("the review: %d, %v", code, err)
		}
	})
	if err := json.Unmarshal([]byte(out), &doc); err != nil || !strings.Contains(doc.HiddenFilesError, records[0]) || len(doc.HiddenFiles) != 0 {
		t.Errorf("hidden_files_error = %q, %v; want the record named", doc.HiddenFilesError, err)
	}
	asked = nil
	if code, err := approveSharedFile(t.Context(), repo, name, "", false, false, answer(true)); code != 0 || err != nil || row().Approved || row().Changed {
		t.Fatalf("reset: %d, %v, %+v", code, err, row())
	}
	if len(asked) != 1 || !strings.Contains(asked[0], "every") {
		t.Errorf("question = %q, want every approval named", asked)
	}
	// The digest form never opens a Git-ignored file, which is approved as a path.
	if code, err := approveSharedFile(t.Context(), repo, ".local", shown, true, false, nil); code != 1 || err == nil {
		t.Fatalf("a digest for another kind of file: %d, %v", code, err)
	}
	for _, args := range [][]string{{"--share-file", name, "--digest", shown}, {"--share-file", name, "--digest", shown, "--yes", "--share-folders"}, {"--share-file", name, "--share-file", name}, {"--share-file", name, "--secret"}, {"--unshare-file", name, "--digest", shown, "--yes", "--secret"}, {"--yes", "--digest", shown, "--secret"}} {
		var refusal *ui.UsageError
		if code, err := (&app{}).cmdApprove(args); code != 2 || !errors.As(err, &refusal) {
			t.Errorf("%q: %d, %v, want a usage refusal", args, code, err)
		}
	}
}

// A program resets the record of approved hidden files only when it is damaged, so the call can never
// remove approvals coop can still read.
func TestApproveResetsOnlyADamagedRecordOfHiddenFiles(t *testing.T) {
	repo, git := gitrepo.New(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	const name = "list.pem"
	if err := os.WriteFile(filepath.Join(repo, name), []byte("public\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-qm", "list")
	a := &app{cfg: &config.Config{RepoOverride: repo}}
	reset := func() (int, error) { return a.cmdApprove([]string{"--reset-hidden-files", "--yes"}) }
	review := func() (doc struct {
		Files  []approveHiddenFileJSON `json:"hidden_files"`
		Error  string                  `json:"hidden_files_error"`
		Reason string                  `json:"hidden_files_error_reason"`
	}) {
		t.Helper()
		out := captureStdout(t, func() {
			if code, err := a.approveJSON(repo, false); code != 0 || err != nil {
				t.Errorf("the review: %d, %v", code, err)
			}
		})
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	refused := func(when string) {
		t.Helper()
		if code, err := reset(); code != 1 || err == nil || !strings.Contains(err.Error(), "not damaged") {
			t.Errorf("%s: %d, %v; want a refusal that says the record is not damaged", when, code, err)
		}
	}
	refused("no record")
	if err := box.ApproveTrackedFile(t.Context(), repo, name, "", func(box.HiddenFile) bool { return true }); err != nil {
		t.Fatal(err)
	}
	refused("a healthy record")
	if doc := review(); len(doc.Files) != 1 || !doc.Files[0].Approved || doc.Reason != "" {
		t.Fatalf("a refused reset changed the review: %+v", doc)
	}
	records, err := filepath.Glob(filepath.Join(os.Getenv(box.ServiceStateRootEnv), "tracked-file-approvals", "*.json"))
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %q, %v", records, err)
	}
	if err := os.WriteFile(records[0], []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if doc := review(); doc.Error == "" || doc.Reason != "damaged_record" {
		t.Errorf("a damaged record: %+v, want its reason", doc)
	}
	if code, err := reset(); code != 0 || err != nil {
		t.Fatalf("reset: %d, %v", code, err)
	}
	if doc := review(); doc.Error != "" || doc.Reason != "" || len(doc.Files) != 1 || doc.Files[0].Approved || doc.Files[0].Changed {
		t.Errorf("after the reset: %+v, want the file hidden", doc)
	}
	refused("a second reset")
	// Any other failure to read the record is not one a reset answers.
	if err := os.Remove(records[0]); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(records[0], 0o700); err != nil {
		t.Fatal(err)
	}
	if doc := review(); doc.Error == "" || doc.Reason != "" {
		t.Errorf("a record that is a folder: %+v, want an error without a reason", doc)
	}
	refused("a record that is a folder")

	for _, args := range [][]string{{"--reset-hidden-files", "--json"}, {"--reset-hidden-files", "--yes", "--digest", strings.Repeat("a", 64)}, {"--reset-hidden-files", "--yes", "--share-file", name}, {"--reset-hidden-files", "--yes", "--case-exposure"}} {
		var refusal *ui.UsageError
		if code, err := a.cmdApprove(args); code != 2 || !errors.As(err, &refusal) {
			t.Errorf("%q: %d, %v, want a usage refusal", args, code, err)
		}
	}
}
