package networkstate

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/egress"
)

// withdraw forgets one project's approval the way `coop net forget` does: read
// the record, then consume it.
func withdraw(t *testing.T, s *Store, project string) {
	t.Helper()
	record, err := s.ApprovalAt(project)
	if err != nil || record.Approval == nil {
		t.Fatalf("ApprovalAt(%s) = %+v, %v", project, record, err)
	}
	removed, err := s.Forget(context.Background(), record)
	if err != nil || !removed {
		t.Fatalf("Forget = (%v, %v)", removed, err)
	}
}

// pendingAfter is what an ordinary launch of this project would find.
func pendingAfter(t *testing.T, s *Store, project string, input Admission) *PendingApproval {
	t.Helper()
	preview, err := PreviewAdmission(s.Path(), project, nil, input)
	if err != nil {
		t.Fatalf("PreviewAdmission: %v", err)
	}
	return preview.Pending
}

// The withdrawal barrier exists because removing an approval is NOT enough to
// fail closed: with the project's YAML gone too, mode resolution falls through
// to coop's built-in default, access nobody re-approved. This is the matrix the design
// named — YAML removed, no rules, each requested mode, a repeat, a deleted
// checkout, unreadable state, and the approval that lifts it.
func TestWithdrawalBarrierRefusesTheDefaultAfterAForget(t *testing.T) {
	filtered, open, offline := egress.Filtered, egress.Open, egress.None
	cases := []struct {
		name    string
		request Admission // what the project asks for AFTER the withdrawal
		refused bool
		barrier bool // refused BY the withdrawal, not by the request itself
	}{
		// The dangerous one: the YAML is gone, so nothing selects a mode and the
		// default would be access nobody approved again.
		{"yaml removed", Admission{}, true, true},
		{"filtered with no rules", Admission{ProjectMode: &filtered}, true, true},
		// These two were already pending on their own request; the barrier is
		// not what refuses them, and it must not make them read as something else.
		{"filtered with rules", Admission{ProjectMode: &filtered, Requests: []egress.Rule{rule("docs.example.com")}}, true, false},
		{"open request", Admission{ProjectMode: &open}, true, false},
		// An offline run has nothing to regain, so the barrier does not stand in
		// its way: refusing it would protect nothing.
		{"offline request", Admission{ProjectMode: &offline}, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := openStore(t)
			project := t.TempDir()
			if err := approve(s, project, egress.Filtered, []egress.Rule{rule("approved.example.com")}, nil); err != nil {
				t.Fatal(err)
			}
			withdraw(t, s, project)
			pending := pendingAfter(t, s, project, tc.request)
			if tc.refused && pending == nil {
				t.Fatalf("a withdrawn project still launched %s", tc.name)
			}
			if !tc.refused {
				if pending != nil {
					t.Fatalf("the barrier refused an offline run: %s", pending.Reason)
				}
				return
			}
			if !strings.HasSuffix(pending.Sentence(), ".") {
				t.Errorf("pending cause is not a sentence: %q", pending.Sentence())
			}
			if tc.barrier && !strings.Contains(pending.Reason, "withdrawn") {
				t.Errorf("the withdrawal was reported as %q", pending.Reason)
			}
			// Admit is the other door into authority, and it is barred too.
			if _, err := s.Admit(project, tc.request); err == nil {
				t.Fatal("Admit walked through the withdrawal barrier")
			}
		})
	}
}

// A second forget is idempotent, and the barrier it left is unchanged.
func TestWithdrawalBarrierSurvivesARepeatedForget(t *testing.T) {
	s := openStore(t)
	project := t.TempDir()
	if err := approve(s, project, egress.Filtered, []egress.Rule{rule("a.example.com")}, nil); err != nil {
		t.Fatal(err)
	}
	record, err := s.ApprovalAt(project)
	if err != nil {
		t.Fatal(err)
	}
	withdraw(t, s, project)
	if removed, err := s.Forget(context.Background(), record); err != nil || removed {
		t.Fatalf("a second forget = (%v, %v), want no removal", removed, err)
	}
	if pendingAfter(t, s, project, Admission{}) == nil {
		t.Fatal("a repeated forget cleared the barrier")
	}
}

// The case forget exists for: the checkout is gone, so nothing else can reach
// the record — and the barrier still has to outlive it, because a checkout can
// come back at the same path.
func TestWithdrawalBarrierOutlivesADeletedCheckout(t *testing.T) {
	s := openStore(t)
	project := filepath.Join(t.TempDir(), "checkout")
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := approve(s, project, egress.Filtered, []egress.Rule{rule("gone.example.com")}, nil); err != nil {
		t.Fatal(err)
	}
	record, err := s.ApprovalAt(project)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(project); err != nil {
		t.Fatal(err)
	}
	if removed, err := s.Forget(context.Background(), record); err != nil || !removed {
		t.Fatalf("Forget on a deleted checkout = (%v, %v)", removed, err)
	}
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	if pendingAfter(t, s, project, Admission{}) == nil {
		t.Fatal("a recreated checkout inherited the built-in default after a withdrawal")
	}
}

// A marker coop cannot read is not a marker it may ignore: an unreadable or
// mis-filed barrier fails the read instead of quietly reporting "not withdrawn".
func TestUnreadableWithdrawalFailsClosed(t *testing.T) {
	s := openStore(t)
	project := t.TempDir()
	if err := approve(s, project, egress.Filtered, []egress.Rule{rule("b.example.com")}, nil); err != nil {
		t.Fatal(err)
	}
	id, err := s.projectID(project)
	if err != nil {
		t.Fatal(err)
	}
	withdraw(t, s, project)
	path := filepath.Join(s.Path(), withdrawalRecord(id))
	for _, content := range []string{"", "{", `{"version":1,"project_id":"` + id + `"}`, `{"version":3,"project_id":"` + id + `"}`, `{"version":2,"project_id":"deadbeef"}`} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := PreviewAdmission(s.Path(), project, nil, Admission{}); err == nil {
			t.Fatalf("a withdrawal marker containing %q was ignored", content)
		}
		if _, err := s.Admit(project, Admission{}); err == nil {
			t.Fatalf("Admit ignored a withdrawal marker containing %q", content)
		}
	}
	if err := os.WriteFile(path, []byte(`{"version":1,"project_id":"`+id+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	want := "network withdrawal " + path + " is version 1; this co:op reads version 2"
	if _, err := s.Admit(project, Admission{}); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("a version 1 withdrawal = %v; want %q", err, want)
	}
}

// The only thing that lifts the barrier is a fresh human approval — including
// an approval of an empty request, which is how a project whose YAML is gone
// gets moving again.
func TestFreshApprovalClearsTheWithdrawalBarrier(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  egress.Mode
		rules []egress.Rule
	}{
		{"empty request", egress.Filtered, nil},
		{"the same rules as before", egress.Filtered, []egress.Rule{rule("again.example.com")}},
		{"offline", egress.None, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openStore(t)
			project := t.TempDir()
			if err := approve(s, project, egress.Filtered, []egress.Rule{rule("again.example.com")}, nil); err != nil {
				t.Fatal(err)
			}
			withdraw(t, s, project)
			if err := approve(s, project, tc.mode, tc.rules, nil); err != nil {
				t.Fatalf("re-approval: %v", err)
			}
			input := Admission{Requests: tc.rules}
			if pending := pendingAfter(t, s, project, input); pending != nil {
				t.Fatalf("the barrier survived a fresh approval: %s", pending.Reason)
			}
			if _, err := s.Admit(project, input); err != nil {
				t.Fatalf("Admit after a fresh approval: %v", err)
			}
			id, err := s.projectID(project)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(s.Path(), withdrawalRecord(id))); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the withdrawal record is still on disk: %v", err)
			}
		})
	}
}

// The barrier is written BEFORE the grant is cleared, so a crash between the two leaves a stale
// grant behind a durable refusal. The user's withdrawal has taken effect even before cleanup
// finishes; a visible old approval must not resurrect access.
func TestWithdrawalIsPersistedBeforeTheGrantIsCleared(t *testing.T) {
	s := openStore(t)
	project := t.TempDir()
	if err := approve(s, project, egress.Filtered, []egress.Rule{rule("c.example.com")}, nil); err != nil {
		t.Fatal(err)
	}
	id, err := s.projectID(project)
	if err != nil {
		t.Fatal(err)
	}
	record, err := s.ApprovalAt(project)
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("interrupted right after the withdrawal was published")
	observed := false
	s.afterPublish = func(name string) error {
		if name != withdrawalRecord(id) {
			return nil
		}
		observed = true
		data, err := os.ReadFile(filepath.Join(s.Path(), withdrawalRecord(id)))
		var marker Withdrawal
		if err != nil || json.Unmarshal(data, &marker) != nil || marker.Version != withdrawalVersion || marker.ProjectID != id {
			t.Fatalf("withdrawal was not published: %s, %v", data, err)
		}
		if _, err := s.root.Lstat(approvalRecord(id)); err != nil {
			t.Fatalf("approval removed before the withdrawal: %v", err)
		}
		return failure
	}
	t.Cleanup(func() { s.afterPublish = nil })
	if removed, err := s.Forget(context.Background(), record); removed || !errors.Is(err, failure) || !observed {
		t.Fatalf("interrupted real Forget = removed%v, err%v, barrier observed%v", removed, err, observed)
	}
	request := Admission{Requests: []egress.Rule{rule("c.example.com")}}
	if pending := pendingAfter(t, s, project, request); pending == nil || !strings.Contains(pending.Reason, "withdrawn") {
		t.Fatalf("an interrupted withdrawal reused its stale approval: %v", pending)
	}
	if _, err := s.Admit(project, request); err == nil {
		t.Fatal("Admit reused a stale approval after the withdrawal was published")
	}
	// A retry still finishes the retained anchor and approval cleanup.
	record, err = s.ApprovalAt(project)
	if err != nil {
		t.Fatal(err)
	}
	s.afterPublish = nil
	if removed, err := s.Forget(context.Background(), record); err != nil || !removed {
		t.Fatalf("Forget = (%v, %v)", removed, err)
	}
	if pendingAfter(t, s, project, Admission{}) == nil {
		t.Fatal("the completed withdrawal did not fail closed")
	}
}

// Withdrawn names exactly the state `coop net forget` leaves until the next approval, so a running
// editor session can say "withdrawn" instead of "needs review".
func TestWithdrawnLastsUntilTheNextApproval(t *testing.T) {
	s, project := openStore(t), t.TempDir()
	if err := approve(s, project, egress.Filtered, []egress.Rule{rule("docs.example.com")}, nil); err != nil {
		t.Fatal(err)
	}
	if withdrawn, err := s.Withdrawn(project); err != nil || withdrawn {
		t.Fatalf("an approved project reads as withdrawn: %v %v", withdrawn, err)
	}
	withdraw(t, s, project)
	if withdrawn, err := s.Withdrawn(project); err != nil || !withdrawn {
		t.Fatalf("a forgotten project does not read as withdrawn: %v %v", withdrawn, err)
	}
	if err := approve(s, project, egress.Filtered, []egress.Rule{rule("docs.example.com")}, nil); err != nil {
		t.Fatal(err)
	}
	if withdrawn, err := s.Withdrawn(project); err != nil || withdrawn {
		t.Fatalf("a project approved again still reads as withdrawn: %v %v", withdrawn, err)
	}
}
