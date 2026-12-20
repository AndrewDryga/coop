package tasks

import (
	"encoding/json"
	"strings"
	"testing"
)

// readLeaseRegistryFile returns the exact bytes of a record in the host-only lease registry.
func readLeaseRegistryFile(t *testing.T, name string) []byte {
	t.Helper()
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	data, err := ReadTaskMetadataFile(registry, name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// A completion window whose fingerprint has another tree format is refused when the index is read,
// never compared as a changed task, and the index file is left exactly as it was.
func TestCompletionWindowRefusesAnotherTreeFormat(t *testing.T) {
	root := t.TempDir()
	archived := taskWithCompletedChecklist(t, root, StateInProgress, "archived")
	if err := CompleteTrustedTask("", root, archived); err != nil {
		t.Fatal(err)
	}
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	id := windows.windows[0].id
	if err := unlockLeaseFile(windows.windows[0].live); err != nil {
		t.Fatal(err)
	}
	windows.windows[0].live = nil
	index, err := ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	record := index.Windows[id]
	fingerprint := record.Baseline[archived.ID]
	fingerprint.TreeFormat = 0
	record.Baseline[archived.ID] = fingerprint
	index.Windows[id] = record
	if err := writeCompletionWindowIndex(root, index); err != nil {
		t.Fatal(err)
	}
	name, err := CompletionWindowIndexName(root)
	if err != nil {
		t.Fatal(err)
	}
	before := readLeaseRegistryFile(t, name)
	if _, err := ReadCompletionWindowIndex(root); err == nil || !strings.Contains(err.Error(), "tree format 0; this co:op reads tree format 1") {
		t.Fatalf("ReadCompletionWindowIndex = %v; want a refusal naming the tree format found and the one read", err)
	}
	if err := ReconcileCompletionWindows([]string{root}); err == nil {
		t.Fatal("startup recovery went on over a window it cannot read")
	}
	if after := readLeaseRegistryFile(t, name); string(after) != string(before) {
		t.Fatalf("the window index changed: %s", after)
	}
}

// A pending final review whose fingerprint has another tree format is refused, never read as a
// changed archive, and its file stays as it was.
func TestPendingReviewRefusesAFingerprintWithoutTreeFormat(t *testing.T) {
	repo, root, _, assignment, done, plan := pendingReviewTestCompletion(t)
	if err := assignment.Lease.MarkCompletedForReview(repo, done, plan, false); err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	record, _, err := readPendingReviewRecord(root, done.ID)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	delete(raw["fingerprint"].(map[string]any), "tree_format")
	if data, err = json.Marshal(raw); err != nil {
		t.Fatal(err)
	}
	name, err := pendingReviewRecordName(root, done.ID)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	if err := AtomicWriteTaskFile(registry, name, append(data, '\n')); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readPendingReviewRecord(root, done.ID); err == nil || !strings.Contains(err.Error(), "tree format 0; this co:op reads tree format 1") {
		t.Fatalf("readPendingReviewRecord = %v; want a refusal naming the tree format found and the one read", err)
	}
	if _, err := LoadPendingReviews(repo, []string{root}); err == nil || !strings.Contains(err.Error(), "tree format 0") {
		t.Fatalf("LoadPendingReviews = %v; want the same refusal", err)
	}
	if after := readLeaseRegistryFile(t, name); string(after) != string(append(data, '\n')) {
		t.Fatalf("the pending review record changed: %s", after)
	}
}

// A task owner record of another version is refused, not read as no owner, so the task stays
// claimed, and the record is left exactly as it was.
func TestTaskOwnerRecordOfAnotherVersionIsRefused(t *testing.T) {
	root := t.TempDir()
	name, err := taskOwnerRecordName(root, "claimed-long-ago")
	if err != nil {
		t.Fatal(err)
	}
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		t.Fatal(err)
	}
	body := `{"version":1,"task_id":"claimed-long-ago","source":"interactive-claim","user":"ada","host":"workstation","claimed_at":"2026-01-02T03:04:05Z"}` + "\n"
	if err := AtomicWriteTaskFile(registry, name, []byte(body)); err != nil {
		t.Fatal(err)
	}
	_ = registry.Close()
	if record, ok, err := ReadTaskOwnerRecord(root, "claimed-long-ago"); err == nil || ok ||
		!strings.Contains(err.Error(), "task claimed-long-ago is version 1; this co:op reads version 2") {
		t.Fatalf("ReadTaskOwnerRecord = %+v, ok=%v, err=%v; want a refusal naming the version found and the one read", record, ok, err)
	}
	if after := readLeaseRegistryFile(t, name); string(after) != body {
		t.Fatalf("the owner record changed: %s", after)
	}
}
