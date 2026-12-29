package networkstate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/randid"
)

// approve is the ordinary host sequence: review the diff, then commit exactly
// the view that was reviewed.
func approve(s *Store, project string, mode egress.Mode, requests []egress.Rule, bundles []egress.Bundle) error {
	services, err := approvalServiceDigests(requests)
	if err != nil {
		return err
	}
	review, err := s.ReviewApproval(project, mode, requests, bundles, services, nil, nil)
	if err != nil {
		return err
	}
	return s.Approve(context.Background(), project, mode, requests, bundles, services, nil, nil, review.Digest)
}

// approvalServiceDigests stands in for the box's Compose read: one stable digest
// per requested service name.
func approvalServiceDigests(requests []egress.Rule) (map[string]string, error) {
	var out map[string]string
	for _, request := range requests {
		if request.To.Service == "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		sum := sha256.Sum256([]byte("definition of " + request.To.Service))
		out[request.To.Service] = hex.EncodeToString(sum[:])
	}
	return out, nil
}

func TestApprovedServicesKeepsReviewedDependenciesWithoutGrantingThem(t *testing.T) {
	db := egress.Rule{To: egress.Destination{Service: "db"}, Protocol: "tcp", Ports: []int{5432}}
	digests := map[string]string{"db": strings.Repeat("a", 64), "cache": strings.Repeat("b", 64)}
	got, err := approvedServices([]egress.Rule{db}, digests)
	if err != nil || !reflect.DeepEqual(got, digests) {
		t.Fatalf("approved services = %v, %v; want direct service and reviewed dependency", got, err)
	}
}

func TestApprovalReviewPublishesOnlyReviewedRules(t *testing.T) {
	s, project := openStore(t), t.TempDir()
	requests := []egress.Rule{rule("reviewed.example.com")}
	before := inventory(t, s)
	review, err := s.ReviewApproval(project, egress.Filtered, requests, nil, nil, nil, nil)
	if err != nil || review.Before != nil || review.After == nil || !randid.IsHex(review.Digest, 64) {
		t.Fatal(review, err)
	}
	afterReview := inventory(t, s)
	delete(afterReview, projectAnchorName(review.After.ProjectID, review.After.ProjectAnchor))
	if !reflect.DeepEqual(before, afterReview) {
		t.Fatal("review published network authority")
	}
	if _, err := os.Lstat(filepath.Join(project, ProjectApprovalMarker)); err != nil {
		t.Fatal("review did not prepare its non-authoritative project binding", err)
	}
	// Neither the displayed copy nor the caller's slice is the stored decision.
	review.After.Posture = egress.Open
	review.After.Envelope[0].To.Domain = "changed-display.example.com"
	review.After.Envelope[0].Ports[0] = 9443
	if err := s.Approve(context.Background(), project, egress.Filtered, requests, nil, nil, nil, nil, review.Digest); err != nil {
		t.Fatal(err)
	}
	approval, err := s.Approval(project)
	if err != nil || approval.Posture != egress.Filtered || !reflect.DeepEqual(approval.Envelope, []egress.Rule{rule("reviewed.example.com")}) {
		t.Fatal("display mutation became a grant", approval, err)
	}
	// The same digest describes a view that no longer exists.
	if err := s.Approve(context.Background(), project, egress.Filtered, requests, nil, nil, nil, nil, review.Digest); !errors.Is(err, ErrApprovalChanged) {
		t.Fatal("stale review published again", err)
	}
	mode := egress.Filtered
	captured, err := s.Admit(project, Admission{InvocationMode: &mode, Requests: approval.Envelope})
	if err != nil {
		t.Fatal(err)
	}
	if err := approve(s, project, egress.None, nil, nil); err != nil {
		t.Fatal(err)
	}
	retained, err := s.LoadSnapshot(project, captured.Fingerprint)
	if err != nil || !retained.Domain("reviewed.example.com", 443).Allowed {
		t.Fatal("new approval rewrote an existing run capture", err)
	}
}

func TestApprovalReviewReenrollsAMovedProjectMarker(t *testing.T) {
	s := openStore(t)
	base := t.TempDir()
	oldPath := filepath.Join(base, "old")
	newPath := filepath.Join(base, "new")
	if err := os.Mkdir(oldPath, 0o755); err != nil {
		t.Fatal(err)
	}
	requests := []egress.Rule{rule("docs.example.com")}
	oldReview, err := s.ReviewApproval(oldPath, egress.Filtered, requests, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	oldAnchor := filepath.Join(s.Path(), projectAnchorName(oldReview.After.ProjectID, oldReview.After.ProjectAnchor))
	if err := os.Rename(oldPath, newPath); err != nil {
		t.Fatal(err)
	}
	newReview, err := s.ReviewApproval(newPath, egress.Filtered, requests, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("review moved project: %v", err)
	}
	if newReview.After.ProjectID == oldReview.After.ProjectID || newReview.After.ProjectAnchor == oldReview.After.ProjectAnchor {
		t.Fatalf("moved project kept its old binding: old=%+v new=%+v", oldReview.After, newReview.After)
	}
	if _, err := os.Stat(oldAnchor); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old private anchor survived re-enrollment: %v", err)
	}
	if err := s.Approve(context.Background(), newPath, egress.Filtered, requests, nil, nil, nil, nil, newReview.Digest); err != nil {
		t.Fatalf("approve moved project: %v", err)
	}
}

func TestApprovalReviewCopiedMarkerCannotRetireAnotherProjectsAnchor(t *testing.T) {
	s := openStore(t)
	projectA, projectB := t.TempDir(), t.TempDir()
	requests := []egress.Rule{rule("docs.example.com")}
	reviewA, err := s.ReviewApproval(projectA, egress.Filtered, requests, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	marker, err := os.ReadFile(filepath.Join(projectA, ProjectApprovalMarker))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectB, ProjectApprovalMarker), marker, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReviewApproval(projectB, egress.Filtered, requests, nil, nil, nil, nil); err == nil {
		t.Fatal("a copied marker was accepted as a moved checkout")
	}
	if err := s.validateProjectAnchor(projectA, reviewA.After); err != nil {
		t.Fatalf("copied marker retired the original project's private anchor: %v", err)
	}
	if err := s.Approve(context.Background(), projectA, egress.Filtered, requests, nil, nil, nil, nil, reviewA.Digest); err != nil {
		t.Fatalf("original review could not commit after copied-marker attempt: %v", err)
	}
}

func TestApprovalReviewExplainsHowToRecoverAMalformedReservedMarker(t *testing.T) {
	s, project := openStore(t), t.TempDir()
	if err := os.WriteFile(filepath.Join(project, ProjectApprovalMarker), []byte("not coop\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := s.ReviewApproval(project, egress.Filtered, []egress.Rule{rule("docs.example.com")}, nil, nil, nil, nil)
	if err == nil {
		t.Fatal("malformed reserved marker was accepted")
	}
	for _, want := range []string{"ls -l -- ./.coop-network-approval", "rm -- ./.coop-network-approval", "coop approve"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("recovery error lacks %q: %v", want, err)
		}
	}
}

// A marker naming this project's own pair whose private anchor is gone names nothing this store
// holds, and no approval exists for the folder. The next review replaces it with a new pair, and the
// project can be approved without a step by hand.
func TestApprovalReviewReplacesAMarkerWhoseAnchorIsGone(t *testing.T) {
	s, project := openStore(t), t.TempDir()
	requests := []egress.Rule{rule("docs.example.com")}
	review, err := s.ReviewApproval(project, egress.Filtered, requests, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(s.Path(), projectAnchorName(review.After.ProjectID, review.After.ProjectAnchor))); err != nil {
		t.Fatal(err)
	}
	again, err := s.ReviewApproval(project, egress.Filtered, requests, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("review with a marker whose anchor is gone: %v", err)
	}
	if again.After.ProjectAnchor == review.After.ProjectAnchor {
		t.Fatal("the review kept the pair whose private half is gone")
	}
	if err := approve(s, project, egress.Filtered, requests, nil); err != nil {
		t.Fatalf("approving after the review replaced the marker: %v", err)
	}
}

func TestApprovalDigestBindsTheExactReviewedRequest(t *testing.T) {
	s, project := openStore(t), t.TempDir()
	requests := []egress.Rule{rule("reviewed.example.com")}
	review, err := s.ReviewApproval(project, egress.Filtered, requests, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	changes := map[string]func() error{
		"other rules": func() error {
			return s.Approve(context.Background(), project, egress.Filtered, []egress.Rule{rule("other.example.com")}, nil, nil, nil, nil, review.Digest)
		},
		"other mode": func() error {
			return s.Approve(context.Background(), project, egress.Open, nil, nil, nil, nil, nil, review.Digest)
		},
		"other digest": func() error {
			return s.Approve(context.Background(), project, egress.Filtered, requests, nil, nil, nil, nil, strings.Repeat("a", 64))
		},
		"no digest": func() error {
			return s.Approve(context.Background(), project, egress.Filtered, requests, nil, nil, nil, nil, "")
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			if err := change(); err == nil {
				t.Fatal("a decision made against another view was published")
			}
			if got, err := s.Approval(project); err != nil || got != nil {
				t.Fatal("refused approval left authority", got, err)
			}
		})
	}
	// A concurrent owner's commit invalidates a review taken before it.
	other, err := OpenExisting(s.Path(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := approve(other, project, egress.Filtered, []egress.Rule{rule("second.example.com")}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Approve(context.Background(), project, egress.Filtered, requests, nil, nil, nil, nil, review.Digest); !errors.Is(err, ErrApprovalChanged) {
		t.Fatal("stale review overwrote a concurrent decision", err)
	}
	approval, err := s.Approval(project)
	if err != nil || len(approval.Envelope) != 1 || approval.Envelope[0].To.Domain != "second.example.com" {
		t.Fatal("concurrent reviews merged grants", approval, err)
	}
}

func TestApprovalRefusesLostIdentityAndCancellation(t *testing.T) {
	for _, change := range []string{"key", "root", "project", "alias", "cancel"} {
		t.Run(change, func(t *testing.T) {
			s, project := openStore(t), t.TempDir()
			argument := project
			if change == "alias" {
				argument = filepath.Join(t.TempDir(), "project-alias")
				if err := os.Symlink(project, argument); err != nil {
					t.Fatal(err)
				}
			}
			requests := []egress.Rule{rule("reviewed.example.com")}
			review, err := s.ReviewApproval(argument, egress.Filtered, requests, nil, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			projectID := review.After.ProjectID
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch change {
			case "key":
				err = os.WriteFile(filepath.Join(s.Path(), "owner.key"), []byte(strings.Repeat("x", 32)), 0o600)
			case "root":
				err = os.Chmod(s.Path(), 0o755)
			case "project":
				err = os.Rename(project, project+"-original")
				if err == nil {
					err = os.Mkdir(project, 0o700)
				}
			case "alias":
				err = os.Remove(argument)
				if err == nil {
					err = os.Symlink(t.TempDir(), argument)
				}
			case "cancel":
				cancel()
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Approve(ctx, argument, egress.Filtered, requests, nil, nil, nil, nil, review.Digest); err == nil {
				t.Fatal("changed identity or cancellation published a grant")
			}
			if _, err := os.Stat(filepath.Join(s.Path(), "approval-"+projectID+".json")); !os.IsNotExist(err) {
				t.Fatal("refused approval left authority", err)
			}
		})
	}
}

// A marker coop approve cannot use is refused in plain words, and the steps to look at it, remove it
// and approve again come once.
func TestApproveRefusesAMarkerItCannotUseInPlainWords(t *testing.T) {
	requests := []egress.Rule{rule("docs.example.com")}
	for name, test := range map[string]struct {
		marker func(t *testing.T, s *Store) string
		says   string
	}{
		"copied in place": {func(t *testing.T, s *Store) string {
			project := filepath.Join(t.TempDir(), "repo")
			if err := os.Mkdir(project, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := approve(s, project, egress.Filtered, requests, nil); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(project, project+".old"); err != nil {
				t.Fatal(err)
			}
			copyMarker(t, project+".old", project)
			return project
		}, "this folder's network approval marker is not the file co:op made for it, as after a copy"},
		"copied from another checkout": {func(t *testing.T, s *Store) string {
			original, copied := t.TempDir(), t.TempDir()
			if err := approve(s, original, egress.Filtered, requests, nil); err != nil {
				t.Fatal(err)
			}
			copyMarker(t, original, copied)
			return copied
		}, "this folder's network approval marker came from another checkout, as after a copy"},
		"not in co:op's format": {func(t *testing.T, s *Store) string {
			project := t.TempDir()
			if err := os.WriteFile(filepath.Join(project, ProjectApprovalMarker), []byte("not coop\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			return project
		}, "this folder's network approval marker is not in co:op's format"},
	} {
		t.Run(name, func(t *testing.T) {
			s := openStore(t)
			project := test.marker(t, s)
			_, err := s.ReviewApproval(project, egress.Filtered, requests, nil, nil, nil, nil)
			if err == nil || !strings.HasPrefix(err.Error(), test.says+"; ") || strings.Count(err.Error(), "coop approve") != 1 ||
				!strings.Contains(err.Error(), "rm -- ./.coop-network-approval") {
				t.Fatalf("review = %v, want %q and the steps once", err, test.says)
			}
			for _, jargon := range []string{"two-link", "identity", "anchor", "reserved"} {
				if strings.Contains(err.Error(), jargon) {
					t.Errorf("the refusal says %q: %v", jargon, err)
				}
			}
		})
	}
}

// A marker that names state this store never held, as after Coop's state folder was removed or the
// checkout came from another computer, grants nothing. A launch asks about the project as a new one,
// and coop approve replaces the marker with one of its own.
func TestApproveReplacesAMarkerThatNamesStateThisStoreNeverHeld(t *testing.T) {
	requests := []egress.Rule{rule("docs.example.com")}
	// The marker another store made for a checkout at this same path.
	other, project := openStore(t), filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := approve(other, project, egress.Filtered, requests, nil); err != nil {
		t.Fatal(err)
	}
	stale, err := os.ReadFile(filepath.Join(project, ProjectApprovalMarker))
	if err != nil || !IsProjectMarkerBody(string(stale)) {
		t.Fatal("setup: no marker in co:op's format", err)
	}
	s := openStore(t)
	// While the other store still holds the marker's private half, the marker is in use there:
	// this store leaves it alone and says how to look at it.
	if _, err := s.ReviewApproval(project, egress.Filtered, requests, nil, nil, nil, nil); err == nil ||
		!strings.Contains(err.Error(), "rm -- ./.coop-network-approval") {
		t.Fatalf("review of a marker another store still uses = %v, want the guarded refusal", err)
	}
	if now, _ := os.ReadFile(filepath.Join(project, ProjectApprovalMarker)); string(now) != string(stale) {
		t.Fatal("this store changed a marker another store still uses")
	}
	// The other store is removed, as with its state folder: the marker's file has one name left.
	if err := os.RemoveAll(other.Path()); err != nil {
		t.Fatal(err)
	}
	preview, err := s.admissionPreview(project, Admission{Requests: requests})
	if err != nil || preview.Pending == nil {
		t.Fatalf("launch with a stale marker = %+v, %v, want a pending approval and no grant", preview, err)
	}
	if now, _ := os.ReadFile(filepath.Join(project, ProjectApprovalMarker)); string(now) != string(stale) {
		t.Fatal("a launch that only looks changed the marker")
	}
	if err := approve(s, project, egress.Filtered, requests, nil); err != nil {
		t.Fatalf("approve with a stale marker: %v", err)
	}
	fresh, err := os.ReadFile(filepath.Join(project, ProjectApprovalMarker))
	if err != nil || !IsProjectMarkerBody(string(fresh)) || string(fresh) == string(stale) {
		t.Fatalf("approve kept the stale marker or left none: %q, %v", fresh, err)
	}
	if preview, err := s.admissionPreview(project, Admission{Requests: requests}); err != nil || preview.Pending != nil {
		t.Fatalf("after the approval = %+v, %v, want an admitted project", preview, err)
	}
}

// A folder this store approved is not a new project. A marker there that names state the store never
// held is still refused: the folder may have been replaced since the approval.
func TestApproveStillRefusesAnUnknownMarkerInAnApprovedFolder(t *testing.T) {
	s, project := openStore(t), filepath.Join(t.TempDir(), "repo")
	requests := []egress.Rule{rule("docs.example.com")}
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := approve(s, project, egress.Filtered, requests, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(project, project+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	unknown := projectAnchorBody(strings.Repeat("a", 64), strings.Repeat("b", 32))
	if err := os.WriteFile(filepath.Join(project, ProjectApprovalMarker), unknown, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReviewApproval(project, egress.Filtered, requests, nil, nil, nil, nil); err == nil ||
		!strings.Contains(err.Error(), "rm -- ./.coop-network-approval") {
		t.Fatalf("review = %v, want the guarded refusal", err)
	}
	if now, _ := os.ReadFile(filepath.Join(project, ProjectApprovalMarker)); string(now) != string(unknown) {
		t.Fatal("the refused review changed the marker")
	}
}

// copyMarker puts a copy of one checkout's marker in another folder: the bytes, never the hard link.
func copyMarker(t *testing.T, from, to string) {
	t.Helper()
	if err := os.MkdirAll(to, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(from, ProjectApprovalMarker))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(to, ProjectApprovalMarker), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Each way a marker stops proving its folder is said in plain words, with no jargon and no remedy:
// the launch and coop net print "coop approve" once, after it.
func TestMarkerDriftSaysWhatHappenedToTheMarker(t *testing.T) {
	requests := []egress.Rule{rule("example.com")}
	for name, test := range map[string]struct {
		change func(t *testing.T, project string) string
		reason string
	}{
		"deleted, as git clean -x does": {func(t *testing.T, project string) string {
			if err := os.Remove(filepath.Join(project, ProjectApprovalMarker)); err != nil {
				t.Fatal(err)
			}
			return project
		}, "this project's network approval marker is gone, as after git clean -x"},
		"written over in place": {func(t *testing.T, project string) string {
			overwriteMarker(t, project)
			return project
		}, "this project's network approval marker was written over"},
		"moved with its marker": {func(t *testing.T, project string) string {
			moved := filepath.Join(filepath.Dir(project), "moved")
			if err := os.Rename(project, moved); err != nil {
				t.Fatal(err)
			}
			return moved
		}, "this checkout has a network approval marker but no approval for its current location"},
		"swapped for another folder": {func(t *testing.T, project string) string {
			if err := os.Rename(project, filepath.Join(filepath.Dir(project), "aside")); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(project, 0o755); err != nil {
				t.Fatal(err)
			}
			return project
		}, " was replaced since it was approved"},
	} {
		t.Run(name, func(t *testing.T) {
			s := openStore(t)
			project := filepath.Join(t.TempDir(), "repo")
			if err := os.Mkdir(project, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := approve(s, project, egress.Filtered, requests, nil); err != nil {
				t.Fatal(err)
			}
			path := test.change(t, project)
			preview, err := s.admissionPreview(path, Admission{Requests: requests})
			if err != nil || preview.Pending == nil || !strings.HasSuffix(preview.Pending.Reason, test.reason) {
				t.Fatalf("pending = %+v, %v; want %q", preview.Pending, err, test.reason)
			}
			for _, text := range []string{preview.Pending.Reason, preview.Pending.Sentence()} {
				for _, jargon := range []string{"coop approve", "two-link", "network identity", "anchor"} {
					if strings.Contains(text, jargon) {
						t.Errorf("%q says %q", text, jargon)
					}
				}
			}
		})
	}
}

// An approval is bound to a DIRECTORY, not to the name of one. Moving the
// approved project aside and putting another checkout at the same path must not
// hand that checkout its grants.
func TestApprovalRefusesAReplacedProjectDirectory(t *testing.T) {
	s := openStore(t)
	base := t.TempDir()
	project := filepath.Join(base, "repo")
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := approve(s, project, egress.Filtered, []egress.Rule{rule("example.com")}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Admit(project, Admission{Requests: []egress.Rule{rule("example.com")}}); err != nil {
		t.Fatal("the approved directory was refused", err)
	}
	if err := os.Rename(project, filepath.Join(base, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := s.Admit(project, Admission{Requests: []egress.Rule{rule("example.com")}})
	if err == nil || !strings.Contains(err.Error(), "was replaced since it was approved") {
		t.Fatalf("a replacement at the approved path inherited its grants: %v", err)
	}
	preview, err := s.admissionPreview(project, Admission{Requests: []egress.Rule{rule("example.com")}})
	if err != nil {
		t.Fatal(err)
	}
	if preview.Pending == nil || !strings.Contains(preview.Pending.Error(), "was replaced since it was approved") {
		t.Fatalf("coop net did not report the replacement: %+v", preview)
	}
	// Reviewing it again rebinds the approval to the directory that is there now.
	if err := approve(s, project, egress.Filtered, []egress.Rule{rule("example.com")}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Admit(project, Admission{Requests: []egress.Rule{rule("example.com")}}); err != nil {
		t.Fatal("re-approval did not rebind the directory", err)
	}
}

// A project that REQUESTS a sidecar must be able to run it once a human approves
// that request. The envelope check compares rules, and a `service:` rule carries
// no address — so comparing addresses refused the very grant that was approved.
func TestApprovedServiceRequestPassesItsOwnEnvelope(t *testing.T) {
	s, project := openStore(t), t.TempDir()
	request := egress.Rule{To: egress.Destination{Service: "db"}, Protocol: "tcp", Ports: []int{5432, 5433}}
	if err := approve(s, project, egress.Filtered, []egress.Rule{request}, nil); err != nil {
		t.Fatal(err)
	}
	policy, err := s.Admit(project, Admission{Requests: []egress.Rule{request}})
	if err != nil {
		t.Fatalf("the approved service request was refused by its own envelope: %v", err)
	}
	if len(policy.Grants) != 1 || policy.Grants[0].Rule.To.Service != "db" {
		t.Fatalf("the capture did not carry the approved sidecar: %+v", policy.Grants)
	}
	// Narrower is inside the envelope; anything else still needs review.
	narrower := egress.Rule{To: egress.Destination{Service: "db"}, Protocol: "tcp", Ports: []int{5432}}
	if _, err := s.Admit(project, Admission{Requests: []egress.Rule{narrower}}); err != nil {
		t.Fatalf("a narrower service request was refused: %v", err)
	}
	other := egress.Rule{To: egress.Destination{Service: "cache"}, Protocol: "tcp", Ports: []int{5432}}
	if _, err := s.Admit(project, Admission{Requests: []egress.Rule{other}}); err == nil {
		t.Fatal("an unapproved sidecar passed the envelope")
	}
	wider := egress.Rule{To: egress.Destination{Service: "db"}, Protocol: "tcp", Ports: []int{5432, 6000}}
	if _, err := s.Admit(project, Admission{Requests: []egress.Rule{wider}}); err == nil {
		t.Fatal("a wider port set passed the envelope")
	}
}

// Declining a project's first review must leave it as it was before the review, so the next review
// reads the same and the marker means an approval, not a question. An approved project keeps its
// marker through a later decline, since the marker is half of that approval.
func TestDiscardUnapprovedReviewLeavesNoMarkerOnlyBeforeAnApproval(t *testing.T) {
	s, project := openStore(t), t.TempDir()
	marker := filepath.Join(project, ProjectApprovalMarker)
	requests := []egress.Rule{rule("reviewed.example.com")}
	review := func() ApprovalReview {
		t.Helper()
		r, err := s.ReviewApproval(project, egress.Filtered, requests, nil, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	first := review()
	if err := s.DiscardUnapprovedReview(context.Background(), project); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("declined first review left its marker: %v", err)
	}
	if _, err := s.root.Lstat(projectAnchorName(first.After.ProjectID, first.After.ProjectAnchor)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("declined first review left its private anchor: %v", err)
	}
	second := review()
	if second.Before != nil || second.After.ProjectAnchor == first.After.ProjectAnchor {
		t.Fatal("the next review did not start from scratch", second.Before)
	}
	if err := s.Approve(context.Background(), project, egress.Filtered, requests, nil, nil, nil, nil, second.Digest); err != nil {
		t.Fatal(err)
	}
	if err := s.DiscardUnapprovedReview(context.Background(), project); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(marker); err != nil {
		t.Fatal("a decline removed an approved project's marker", err)
	}
	if _, err := s.Approval(project); err != nil {
		t.Fatal(err)
	}
}
