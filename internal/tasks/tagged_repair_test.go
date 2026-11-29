package tasks

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUnblockAcceptsOneTaggedAuditRepair(t *testing.T) {
	f := newReanchorFixture(t, true)
	f.record.Finding = "the reopened implementation missed the reviewed edge case"
	if err := WriteAuditReopenRecord(f.root, f.record); err != nil {
		t.Fatal(err)
	}

	repair := f.commit(t, "a.txt", "A repaired\n", "Repair the audit finding\n\nCoop-Task: "+f.id)
	got := f.unblock(t, "accept this repair")
	if got.Generation != f.record.Generation || got.Finding != f.record.Finding || got.Subject != f.record.Subject {
		t.Fatalf("unblocked review authority lost its generation, finding, or subject: got=%#v want=%#v", got, f.record)
	}
	if got.TaggedRepair == nil || got.TaggedRepair.Subject != f.record.Subject || got.TaggedRepair.Repair == got.TaggedRepair.Subject {
		t.Fatalf("unblocked record has no exact tagged repair pair: %#v", got.TaggedRepair)
	}
	if got.BaselineHead != repair || !got.Repaired {
		t.Fatalf("unblocked record = %#v, want repaired baseline %s", got, repair)
	}
	if !AuditReopenCurrentValid(f.repo, f.head(), f.id, got) {
		t.Fatal("accepted repair does not validate against current history")
	}
	if missing, _ := CompletionUnbindableTasks(f.repo, got.BaselineHead, got.BaselineHead, []string{f.id}, &got, nil); len(missing) != 0 {
		t.Fatalf("unchanged completion with the accepted repair is missing bindings for %v", missing)
	}
}

func TestUnblockRefusesInvalidTaggedAuditRepairs(t *testing.T) {
	for _, tc := range []struct {
		name string
		add  func(*testing.T, reanchorFixture) string
	}{
		{
			name: "zero-tree repair",
			add: func(t *testing.T, f reanchorFixture) string {
				t.Helper()
				f.git("commit", "-q", "--allow-empty", "-m", "Empty repair\n\nCoop-Task: "+f.id)
				return f.head()
			},
		},
		{
			name: "third binding",
			add: func(t *testing.T, f reanchorFixture) string {
				t.Helper()
				f.commit(t, "a.txt", "A repaired\n", "Repair the audit finding\n\nCoop-Task: "+f.id)
				return f.commit(t, "a.txt", "A repaired again\n", "Another task binding\n\nCoop-Task: "+f.id)
			},
		},
		{
			name: "duplicate trailers",
			add: func(t *testing.T, f reanchorFixture) string {
				t.Helper()
				return f.commitVerbatim(t, "Ambiguous repair\n\nCoop-Task: "+f.id+"\nCoop-Task: "+f.id)
			},
		},
		{
			name: "malformed trailer",
			add: func(t *testing.T, f reanchorFixture) string {
				t.Helper()
				return f.commitVerbatim(t, "Malformed repair\n\nCoop-Task:\nCoop-Task: "+f.id)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReanchorFixture(t, true)
			offender := tc.add(t, f)
			code, err := tasksFolderUnblock(f.repo, f.root, []string{f.id, "go on"})
			if code != -1 {
				t.Errorf("unblock code = %d, want -1", code)
			}
			f.assertRefused(t, "go on", err, "commit "+shortCommit(offender))
		})
	}
}

func TestAcceptedTaggedAuditRepairMustKeepItsContent(t *testing.T) {
	f := newReanchorFixture(t, true)
	repair := f.commit(t, "a.txt", "A repaired\n", "Repair the audit finding\n\nCoop-Task: "+f.id)
	got := f.unblock(t, "accept this repair")

	if err := os.WriteFile(filepath.Join(f.repo, "a.txt"), []byte("A changed after acceptance\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.git("add", "a.txt")
	f.git("commit", "-q", "--amend", "--no-edit")
	if f.head() == repair {
		t.Fatal("fixture: amending repair content did not change the commit")
	}
	if err := ValidateLeasedAuditReopen(f.repo, f.head(), f.id, &got); err == nil {
		t.Fatal("validation accepted changed content for the host-accepted repair")
	}
	if missing, _ := CompletionUnbindableTasks(f.repo, got.BaselineHead, f.head(), []string{f.id}, &got, nil); len(missing) == 0 {
		t.Fatal("completion accepted amended content for the host-accepted repair")
	}
}

func TestPendingTaggedRepairNeedsExplicitHostRetry(t *testing.T) {
	f := newReanchorFixture(t, true)
	f.commit(t, "a.txt", "A repaired\n", "Repair the audit finding\n\nCoop-Task: "+f.id)
	transition, err := prepareBlockedAuditReopenUnblock(f.repo, f.root, f.task, false)
	if err != nil {
		t.Fatal(err)
	}
	if transition.pending == nil || transition.pending.TaggedRepair == nil {
		_ = transition.finish(nil)
		t.Fatalf("prepared pending unblock lost the accepted repair: %#v", transition.pending)
	}
	if err := transition.markPending(); err != nil {
		_ = transition.finish(nil)
		t.Fatal(err)
	}
	if err := transition.finish(nil); err != nil {
		t.Fatal(err)
	}

	pending, ok, err := ReadAuditReopenRecord(f.root, f.id)
	if err != nil || !ok || !pending.UnblockPending || pending.TaggedRepair == nil {
		t.Fatalf("pending unblock record = %#v ok=%v err=%v", pending, ok, err)
	}
	if AuditReopenCurrentValid(f.repo, f.head(), f.id, pending) {
		t.Fatal("pending tagged repair became active without the explicit host retry")
	}
	if missing, _ := CompletionUnbindableTasks(f.repo, f.head(), f.head(), []string{f.id}, &pending, nil); len(missing) == 0 {
		t.Fatal("completion accepted the non-authorizing pending tagged repair")
	}
	if current, ok := mustCurrentTask(t, f.root, f.id); !ok || current.State != StateBlocked {
		t.Fatalf("task after markPending = %#v ok=%v, want blocked", current, ok)
	}

	if code, err := tasksFolderUnblock(f.repo, f.root, []string{f.id, "retry the host unblock"}); code != 0 || err != nil {
		t.Fatalf("explicit host retry = code %d, %v", code, err)
	}
	active, ok, err := ReadAuditReopenRecord(f.root, f.id)
	if err != nil || !ok || active.UnblockPending || active.TaggedRepair == nil ||
		!AuditReopenCurrentValid(f.repo, f.head(), f.id, active) {
		t.Fatalf("record after explicit host retry = %#v ok=%v err=%v", active, ok, err)
	}
}
