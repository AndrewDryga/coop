package networkstate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/randid"
)

// A review digest is keyed with this store's key, so the plain hash of the very review it covers,
// the most anyone without the key can compute, never approves; the digest itself does.
func TestApprovalDigestWithoutTheStoreKeyNeverApproves(t *testing.T) {
	s, project := openStore(t), t.TempDir()
	requests := []egress.Rule{rule("docs.example.com")}
	review, err := s.ReviewApproval(project, egress.Filtered, requests, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := canonicalPath(project)
	if err != nil {
		t.Fatal(err)
	}
	view, err := json.Marshal(struct {
		Project string    `json:"project"`
		Before  *Approval `json:"before"`
		After   *Approval `json:"after"`
	}{Project: canonical, Before: review.Before, After: review.After})
	if err != nil {
		t.Fatal(err)
	}
	plain := sha256.Sum256(append([]byte("network-approval-review-v3\x00"), view...))
	if err := s.Approve(context.Background(), project, egress.Filtered, requests, nil, nil, nil, nil, hex.EncodeToString(plain[:])); !errors.Is(err, ErrApprovalChanged) {
		t.Fatalf("an unkeyed digest of the review = %v; want ErrApprovalChanged", err)
	}
	if err := s.Approve(context.Background(), project, egress.Filtered, requests, nil, nil, nil, nil, review.Digest); err != nil {
		t.Fatalf("the review's own digest = %v", err)
	}
}

// Record names do not depend on owner.key: with the key replaced, approvals are still found,
// while snapshots captured under the old key fail their check instead of being trusted.
func TestReplacedKeyKeepsApprovalsAndRefusesOldSnapshots(t *testing.T) {
	s, project := openStore(t), t.TempDir()
	requests := []egress.Rule{rule("docs.example.com")}
	if err := approve(s, project, egress.Filtered, requests, nil); err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.Admit(project, Admission{Requests: requests})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Path(), "owner.key"), randid.Bytes(32), 0o600); err != nil {
		t.Fatal(err)
	}
	replaced, err := Open(s.Path(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer replaced.Close()
	if approval, err := replaced.Approval(project); err != nil || approval == nil {
		t.Fatalf("approval after the key was replaced = %v, %v", approval, err)
	}
	if _, err := replaced.LoadSnapshot(project, snapshot.Fingerprint); err == nil {
		t.Fatal("a snapshot captured under the old key was trusted under the new one")
	}
}

// An approval of another version is not read: every operation on its project refuses, naming the
// file and both versions, and none of them treats the project as unapproved.
func TestAnApprovalOfAnotherVersionIsRefused(t *testing.T) {
	s, project := openStore(t), t.TempDir()
	if err := approve(s, project, egress.Filtered, []egress.Rule{rule("docs.example.com")}, nil); err != nil {
		t.Fatal(err)
	}
	id, err := s.projectID(project)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.Path(), approvalRecord(id))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	record["version"] = 3
	if data, err = json.Marshal(record); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	want := "network approval " + path + " is version 3; this co:op reads version 4"
	if _, err := s.Admit(project, Admission{Requests: []egress.Rule{rule("docs.example.com")}}); err == nil || err.Error() != want {
		t.Fatalf("Admit = %v; want %q", err, want)
	}
	if _, err := s.ApprovalAt(project); err == nil || err.Error() != want {
		t.Fatalf("ApprovalAt = %v; want %q", err, want)
	}
}
