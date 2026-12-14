package networkstate

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

// A fork's stop report offers coop approve for the network reasons, read back from the reason's
// text, and for nothing else: a secret, an SSH server, a rewritten service and a request approve
// refuses each have their own remedy.
func TestAwaitsNetworkApprovalReadsBackEveryNetworkReason(t *testing.T) {
	open := admissionMode(egress.Open)
	a, b := rule("a.example.com"), rule("b.example.com")
	service := egress.Rule{To: egress.Destination{Service: "db"}, Protocol: "tcp", Ports: []int{5432}}
	approvedFiltered := &Approval{Posture: egress.Filtered, Envelope: []egress.Rule{a}}
	approvedService := &Approval{Posture: egress.Filtered, Envelope: []egress.Rule{service}, Services: map[string]string{"db": strings.Repeat("1", 64)}}
	for name, tc := range map[string]struct {
		input    Admission
		approval *Approval
		network  bool
	}{
		"rules, never approved": {input: Admission{Requests: []egress.Rule{a}}, network: true},
		"rules changed":         {input: Admission{Requests: []egress.Rule{a, b}}, approval: approvedFiltered, network: true},
		"open, never approved":  {input: Admission{ProjectMode: open}, network: true},
		"mode changed":          {input: Admission{ProjectMode: open}, approval: approvedFiltered, network: true},
		"services changed":      {input: Admission{Requests: []egress.Rule{service}}, approval: approvedService, network: true},
		"one service rewritten": {input: Admission{Requests: []egress.Rule{service}, Services: map[string]string{"db": strings.Repeat("2", 64)}}, approval: approvedService},
	} {
		pending, err := tc.input.pendingApproval(tc.approval)
		if err != nil || pending == nil {
			t.Fatalf("%s: pending = %v, %v", name, pending, err)
		}
		if got := AwaitsNetworkApproval("Codex cannot start because " + pending.Reason); got != tc.network {
			t.Errorf("%s: AwaitsNetworkApproval(%q) = %v, want %v", name, pending.Reason, got, tc.network)
		}
	}
	for _, reason := range []string{
		"API secret use changed since your last approval",
		"the SSH servers are not approved yet",
		"the network settings cannot be approved: a rule names no port",
		"the network mode changed to open",
	} {
		if AwaitsNetworkApproval(reason) {
			t.Errorf("AwaitsNetworkApproval(%q) = true, want false", reason)
		}
	}
}

// The one pending check: what the file asks for, compared exactly with what a
// human approved. Without an approval only a widening needs one; with one, the
// mode, the rules and the service identities must all match.
func TestPendingApprovalIsTheExactRequest(t *testing.T) {
	filtered, none, open := admissionMode(egress.Filtered), admissionMode(egress.None), admissionMode(egress.Open)
	a, b := rule("a.example.com"), rule("b.example.com")
	service := egress.Rule{To: egress.Destination{Service: "db"}, Protocol: "tcp", Ports: []int{5432}}
	approvedFiltered := &Approval{Posture: egress.Filtered, Envelope: []egress.Rule{a}}
	approvedOpen := &Approval{Posture: egress.Open}
	approvedService := &Approval{Posture: egress.Filtered, Envelope: []egress.Rule{service}, Services: map[string]string{"db": strings.Repeat("1", 64)}}
	for name, tc := range map[string]struct {
		input    Admission
		approval *Approval
		want     string // "" for nothing pending, else a fragment of the reason
	}{
		"default project":               {input: Admission{}},
		"fresh filtered":                {input: Admission{ProjectMode: filtered}},
		"fresh offline":                 {input: Admission{ProjectMode: none}},
		"fresh open":                    {input: Admission{ProjectMode: open}, want: "unrestricted internet access"},
		"fresh open under --egress":     {input: Admission{ProjectMode: open, InvocationMode: filtered}},
		"fresh open under COOP_EGRESS":  {input: Admission{ProjectMode: open, HostPreference: none}},
		"fresh rules":                   {input: Admission{Requests: []egress.Rule{a}}, want: "are not approved yet"},
		"changed rules under offline":   {input: Admission{Requests: []egress.Rule{b}, HostPreference: none}, approval: approvedFiltered},
		"fresh rules under --egress":    {input: Admission{Requests: []egress.Rule{a}, InvocationMode: filtered}, want: "are not approved yet"},
		"approved, same":                {input: Admission{Requests: []egress.Rule{a}}, approval: approvedFiltered},
		"approved, same with mode":      {input: Admission{ProjectMode: filtered, Requests: []egress.Rule{a}}, approval: approvedFiltered},
		"approved, reordered dup":       {input: Admission{Requests: []egress.Rule{a, a}}, approval: approvedFiltered},
		"approved, rule swapped":        {input: Admission{Requests: []egress.Rule{b}}, approval: approvedFiltered, want: "rules changed since your last approval"},
		"approved, rule added":          {input: Admission{Requests: []egress.Rule{a, b}}, approval: approvedFiltered, want: "rules changed since your last approval"},
		"approved, rule removed":        {input: Admission{}, approval: approvedFiltered, want: "rules changed since your last approval"},
		"approved, widened to open":     {input: Admission{ProjectMode: open}, approval: approvedFiltered, want: "mode changed to open since your last approval"},
		"approved, narrowed to offline": {input: Admission{ProjectMode: none}, approval: approvedFiltered, want: "mode changed to offline since your last approval"},
		"approved open, silent file":    {input: Admission{}, approval: approvedOpen},
		"approved open, file filtered":  {input: Admission{ProjectMode: filtered}, approval: approvedOpen, want: "mode changed to filtered since your last approval"},
		"approved open, overridden":     {input: Admission{ProjectMode: filtered, InvocationMode: none}, approval: approvedOpen},
		"service, same definition":      {input: Admission{Requests: []egress.Rule{service}, Services: map[string]string{"db": strings.Repeat("1", 64)}}, approval: approvedService},
		"service, rewritten":            {input: Admission{Requests: []egress.Rule{service}, Services: map[string]string{"db": strings.Repeat("2", 64)}}, approval: approvedService, want: `service "db" changed`},
		"service, identity missing":     {input: Admission{Requests: []egress.Rule{service}}, approval: approvedService, want: "Compose services changed since your last approval"},
		// An open or offline run does not use the project's rules, so they cannot widen it.
		"fresh rules under --egress open":        {input: Admission{Requests: []egress.Rule{a}, InvocationMode: open}},
		"fresh rules under --egress offline":     {input: Admission{Requests: []egress.Rule{a}, InvocationMode: none}},
		"approved, rule added, --egress offline": {input: Admission{Requests: []egress.Rule{a, b}, InvocationMode: none}, approval: approvedFiltered},
		"service rewritten under --egress open":  {input: Admission{Requests: []egress.Rule{service}, Services: map[string]string{"db": strings.Repeat("2", 64)}, InvocationMode: open}, approval: approvedService},
		// COOP_EGRESS yields to a remembered approval, so approving the rules is still a real choice.
		"fresh rules under COOP_EGRESS offline": {input: Admission{Requests: []egress.Rule{a}, HostPreference: none}},
	} {
		t.Run(name, func(t *testing.T) {
			pending, err := tc.input.pendingApproval(tc.approval)
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case tc.want == "" && pending != nil:
				t.Fatalf("pending = %q, want nothing pending", pending.Reason)
			case tc.want != "" && pending == nil:
				t.Fatalf("nothing pending, want %q", tc.want)
			case tc.want != "" && !strings.Contains(pending.Reason, tc.want):
				t.Fatalf("pending = %q, want %q", pending.Reason, tc.want)
			case pending != nil && strings.Contains(pending.Reason, "coop net"):
				t.Fatalf("the reason carries the remedy: %q", pending.Reason)
			}
		})
	}
	if _, err := (Admission{Requests: []egress.Rule{{Protocol: "tls"}}}).pendingApproval(nil); err == nil {
		t.Error("a malformed rule read as a verdict instead of an error")
	}
}

// An approval outranks COOP_EGRESS open or filtered, so a box.egress that is not the approved mode
// needs a review with COOP_EGRESS set, as it does without it, and the refusal names both. Only a
// one-off --egress filtered decides a run without the file's mode.
func TestPendingApprovalNamesAChangedBoxEgress(t *testing.T) {
	filtered, none, open := admissionMode(egress.Filtered), admissionMode(egress.None), admissionMode(egress.Open)
	approved := &Approval{Posture: egress.Filtered}
	const reason = "the network mode changed to offline since your last approval"
	const cause = "Network mode changed to offline since your last approval."
	for name, tc := range map[string]struct {
		input         Admission
		reason, cause string
	}{
		"without COOP_EGRESS": {input: Admission{ProjectMode: none}, reason: reason, cause: cause},
		"COOP_EGRESS=open": {input: Admission{ProjectMode: none, HostPreference: open},
			reason: reason + ", and COOP_EGRESS=open does not override an approval",
			cause:  cause + " COOP_EGRESS=open does not override an approval."},
		"COOP_EGRESS=filtered": {input: Admission{ProjectMode: none, HostPreference: filtered},
			reason: reason + ", and COOP_EGRESS=filtered does not override an approval",
			cause:  cause + " COOP_EGRESS=filtered does not override an approval."},
		"one-off --egress filtered":       {input: Admission{ProjectMode: none, HostPreference: open, InvocationMode: filtered}},
		"approved mode under COOP_EGRESS": {input: Admission{ProjectMode: filtered, HostPreference: open}},
	} {
		t.Run(name, func(t *testing.T) {
			pending, err := tc.input.pendingApproval(approved)
			if err != nil {
				t.Fatal(err)
			}
			if tc.reason == "" {
				if pending != nil {
					t.Fatalf("pending = %q, want nothing pending", pending.Reason)
				}
				return
			}
			if pending == nil {
				t.Fatalf("nothing pending, want %q", tc.reason)
			}
			if pending.Reason != tc.reason || pending.Sentence() != tc.cause {
				t.Fatalf("pending = %q (%q), want %q (%q)", pending.Reason, pending.Sentence(), tc.reason, tc.cause)
			}
		})
	}
}

// Host setups serialize: a second process waits for the first instead of
// building and proving the same images beside it, and gives up only when its
// own context does.
func TestLockSetupSerializesAcrossHandles(t *testing.T) {
	s := openStore(t)
	other, err := Open(s.Path(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	held := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.LockSetup(context.Background(), func() error { close(held); <-release; return nil })
	}()
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(func() {
		unblock()
		select {
		case <-done:
		case <-time.After(wait.Deadline):
			t.Error("setup lock holder did not drain")
		}
	})
	select {
	case <-held:
	case <-time.After(wait.Deadline):
		t.Fatal("setup lock holder did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := other.LockSetup(ctx, func() error { t.Error("the lock was taken twice"); return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting on a held lock = %v, want the caller's deadline", err)
	}
	unblock()
	select {
	case <-done:
	case <-time.After(wait.Deadline):
		t.Fatal("released setup lock holder did not drain")
	}
	ran := false
	if err := other.LockSetup(context.Background(), func() error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("a released lock was not taken: ran=%v err=%v", ran, err)
	}
}
