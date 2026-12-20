package networkstate

import (
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/project"
)

// A pending request is an addition only when everything approved is still asked for as approved.
// Each row changes one thing; the launch runs on the approval for an addition and refuses the rest.
func TestPendingRequestIsAdditiveOnlyWhenItKeepsAllThatWasApproved(t *testing.T) {
	filtered, none, open := admissionMode(egress.Filtered), admissionMode(egress.None), admissionMode(egress.Open)
	a, b := rule("a.example.com"), rule("b.example.com")
	wide := rule("*.example.com")
	db := egress.Rule{To: egress.Destination{Service: "db"}, Protocol: "tcp", Ports: []int{5432}}
	one, two := strings.Repeat("1", 64), strings.Repeat("2", 64)
	secret := func(optional bool, lines ...string) project.Secret {
		return project.Secret{Requests: lines, Optional: optional}
	}
	host := project.SSHHost{Host: "git.example.com", Port: 22}
	other := project.SSHHost{Host: "other.example.com", Port: 22}
	approval := &Approval{
		Posture: egress.Filtered, Envelope: []egress.Rule{a, db}, Services: map[string]string{"db": one},
		Secrets: map[string][]string{"KEY": {"POST https://a.example.com/v1/**"}},
		SSH:     []SSHGrant{{Host: "git.example.com", Port: 22, UseKey: "SHA256:x", HostKeys: []string{"k"}}},
	}
	same := func() Admission {
		return Admission{
			Requests: []egress.Rule{a, db}, Services: map[string]string{"db": one},
			Secrets: project.Secrets{"KEY": secret(false, "POST https://a.example.com/v1/**")},
			SSH:     []project.SSHHost{host},
		}
	}
	for name, tc := range map[string]struct {
		change   func(*Admission)
		additive bool
	}{
		"a rule added":                  {func(in *Admission) { in.Requests = append(in.Requests, b) }, true},
		"filtered to open":              {func(in *Admission) { in.ProjectMode = open }, true},
		"a service added":               {func(in *Admission) { in.Services["cache"] = two }, true},
		"a secret added":                {func(in *Admission) { in.Secrets["OTHER"] = secret(false, "GET https://b.example.com/**") }, true},
		"an SSH host added":             {func(in *Admission) { in.SSH = append(in.SSH, other) }, true},
		"a rule dropped":                {func(in *Admission) { in.Requests = []egress.Rule{db} }, false},
		"a rule added, another dropped": {func(in *Admission) { in.Requests = []egress.Rule{b, db} }, false},
		"a rule widened":                {func(in *Admission) { in.Requests = []egress.Rule{wide, db} }, false},
		"filtered to offline":           {func(in *Admission) { in.ProjectMode = none }, false},
		"an approved service changed":   {func(in *Admission) { in.Requests = append(in.Requests, b); in.Services["db"] = two }, false},
		"a secret dropped":              {func(in *Admission) { in.Secrets = nil }, false},
		"a secret given another line": {func(in *Admission) {
			in.Secrets["KEY"] = secret(false, "POST https://a.example.com/v1/**", "GET https://b.example.com/**")
		}, false},
		"a secret made optional": {func(in *Admission) { in.Secrets["KEY"] = secret(true, "POST https://a.example.com/v1/**") }, false},
		"an SSH host dropped":    {func(in *Admission) { in.SSH = nil }, false},
		"an SSH host's user set": {func(in *Admission) { in.SSH[0].User = "git" }, false},
		"a rule added and a secret dropped": {func(in *Admission) {
			in.Requests = append(in.Requests, b)
			in.Secrets = nil
		}, false},
	} {
		input := same()
		tc.change(&input)
		preview, err := input.preview(approval, false)
		if err != nil || preview.Pending == nil {
			t.Fatalf("%s: pending = %v, %v; want a pending request", name, preview.Pending, err)
		}
		if preview.Pending.Additive != tc.additive {
			t.Errorf("%s: additive = %v, want %v (%s)", name, preview.Pending.Additive, tc.additive, preview.Pending.Reason)
		}
		if !tc.additive {
			continue
		}
		// On the approval nothing of the request is left, and nothing is pending.
		approved := input.OnApproval(approval)
		again, err := approved.preview(approval, false)
		if err != nil || again.Pending != nil || again.Mode != egress.Filtered {
			t.Errorf("%s: on the approval: mode %s, pending %v, %v; want filtered and nothing pending", name, again.Mode, again.Pending, err)
		}
		if !sameRules(approved.Requests, approval.Envelope) || len(approved.Secrets) != 1 || len(approved.SSH) != 1 || len(approved.Services) != 1 {
			t.Errorf("%s: on the approval the admission still holds part of the request: %+v", name, approved)
		}
	}
	// With no approval, a withdrawn one, or an open approval narrowed to filtered, nothing is additive.
	fresh := same()
	if preview, err := fresh.preview(nil, false); err != nil || preview.Pending == nil || preview.Pending.Additive {
		t.Errorf("no approval: pending = %+v, %v; want pending and not additive", preview.Pending, err)
	}
	added := same()
	added.Requests = append(added.Requests, b)
	if preview, err := added.preview(approval, true); err != nil || preview.Pending == nil || preview.Pending.Additive {
		t.Errorf("withdrawn approval: pending = %+v, %v; want pending and not additive", preview.Pending, err)
	}
	narrowed := Admission{ProjectMode: filtered}
	if preview, err := narrowed.preview(&Approval{Posture: egress.Open}, false); err != nil || preview.Pending == nil || preview.Pending.Additive {
		t.Errorf("open to filtered: pending = %+v, %v; want pending and not additive", preview.Pending, err)
	}
}
