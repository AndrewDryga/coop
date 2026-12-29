package networkstate

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/fsidentity"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/randid"
)

var ErrApprovalChanged = errors.New("the request changed while you were reviewing it — run 'coop approve' again")

// ApprovalReview is the plain before/after diff a host operator reviews. Digest
// binds that exact view — the project identity, the stored approval it started
// from and the approval it would write. Approve takes the digest back and
// refuses a decision made against a view that has since changed.
type ApprovalReview struct {
	Before *Approval `json:"before"`
	After  *Approval `json:"after"`
	Digest string    `json:"digest"`
}

// ReviewApproval grants nothing. It prepares a non-authoritative hardlink binding for the project;
// its arguments must be the same snapshot the operator sees, and Approve later authenticates that
// snapshot and binding by their digest. Never re-read repository YAML between review and Approve.
// services carries each `service:` grant's reviewed Compose definition plus its
// startup dependencies. Only the rules grant network access. secrets is box.secrets: the requests
// each saved secret may be used for. ssh is the box.ssh hosts with the client key and host keys the
// person saw and accepted; an entry left out of it stays pending.
func (s *Store) ReviewApproval(project string, mode egress.Mode, requests []egress.Rule, bundles []egress.Bundle, services map[string]string, secrets project.Secrets, ssh []SSHGrant) (ApprovalReview, error) {
	review, _, err := s.reviewApproval(project, mode, requests, bundles, services, secrets, ssh, true)
	return review, err
}

// ReviewApprovalExisting prepares a review only when the project's current hardlink binding can
// be reused byte-for-byte. transition is true when creating or re-enrolling the binding would be
// required; the caller can then take its cross-box exclusive lock and retry ReviewApproval.
func (s *Store) ReviewApprovalExisting(project string, mode egress.Mode, requests []egress.Rule, bundles []egress.Bundle, services map[string]string, secrets project.Secrets, ssh []SSHGrant) (review ApprovalReview, transition bool, err error) {
	review, _, err = s.reviewApproval(project, mode, requests, bundles, services, secrets, ssh, false)
	if errors.Is(err, errProjectAnchorTransition) {
		return ApprovalReview{}, true, nil
	}
	return review, false, err
}

func (s *Store) reviewApproval(project string, mode egress.Mode, requests []egress.Rule, bundles []egress.Bundle, services map[string]string, secrets project.Secrets, ssh []SSHGrant, allowAnchorTransition bool) (ApprovalReview, []egress.Bundle, error) {
	if err := s.intactAuthority(); err != nil {
		return ApprovalReview{}, nil, err
	}
	resolved, err := canonicalPath(project)
	if err != nil {
		return ApprovalReview{}, nil, err
	}
	identity, err := os.Stat(resolved)
	if err != nil || !identity.IsDir() {
		return ApprovalReview{}, nil, errors.New("this project directory does not exist")
	}
	id, err := s.projectID(resolved)
	if err != nil {
		return ApprovalReview{}, nil, err
	}
	after, selected, err := proposedApproval(mode, requests, bundles, services, secrets, ssh)
	if err != nil {
		return ApprovalReview{}, nil, err
	}
	before, err := s.approval(id)
	if err != nil {
		return ApprovalReview{}, nil, err
	}
	anchor, err := s.ensureProjectAnchor(resolved, id, allowAnchorTransition, before)
	if err != nil {
		return ApprovalReview{}, nil, err
	}
	after.ProjectID, after.ProjectAnchor = id, anchor
	if data, err := json.Marshal(after); err != nil || len(data) > maxPrivateRecordBytes {
		return ApprovalReview{}, nil, errors.New("network approval exceeds byte limit")
	}
	digest, err := s.approvalReviewDigest(resolved, before, after)
	if err != nil {
		return ApprovalReview{}, nil, err
	}
	return ApprovalReview{Before: copyApproval(before), After: copyApproval(after), Digest: digest}, selected, nil
}

// ProposedApproval is what a review of these inputs would save, checked and in the canonical form
// an approval stores, without the project's identity and anchor. It reads and writes nothing, so
// `coop approve --json` can show what a yes saves before anything exists to save it in.
func ProposedApproval(mode egress.Mode, requests []egress.Rule, services map[string]string, secrets project.Secrets, ssh []SSHGrant) (*Approval, error) {
	after, _, err := proposedApproval(mode, requests, nil, services, secrets, ssh)
	return after, err
}

func proposedApproval(mode egress.Mode, requests []egress.Rule, bundles []egress.Bundle, services map[string]string, secrets project.Secrets, ssh []SSHGrant) (*Approval, []egress.Bundle, error) {
	if _, err := egress.ParseMode(string(mode)); err != nil {
		return nil, nil, err
	}
	rules, err := egress.NormalizeRules(requests)
	if err != nil {
		return nil, nil, err
	}
	if mode != egress.Filtered && len(rules) != 0 {
		return nil, nil, errors.New("remove box.egress_rules from .agent/project.yaml before approving open or offline — rules only apply in filtered mode")
	}
	selected, err := egress.SelectedBundles(bundles)
	if err != nil {
		return nil, nil, err
	}
	features, err := featureApprovals(rules, selected)
	if err != nil {
		return nil, nil, err
	}
	after := &Approval{Version: networkApprovalVersion, Posture: mode, Envelope: rules, Features: features}
	if after.Services, err = approvedServices(rules, services); err != nil {
		return nil, nil, err
	}
	if after.Secrets, err = CanonicalSecrets(secrets.Requests()); err != nil {
		return nil, nil, err
	}
	after.OptionalSecrets = secrets.Optional()
	if after.SSH, err = CanonicalSSH(ssh); err != nil {
		return nil, nil, err
	}
	return after, selected, nil
}

// DiscardUnapprovedReview undoes what ReviewApproval prepared when the owner declined a project's
// FIRST review: the pending marker would otherwise make the next review say the checkout has a
// marker but no approval, which is not what happened. A project that holds any approval keeps its
// marker, since the marker is that approval's half. Nothing is granted or removed from authority.
func (s *Store) DiscardUnapprovedReview(ctx context.Context, project string) error {
	resolved, err := canonicalPath(project)
	if err != nil {
		return err
	}
	id, err := s.projectID(resolved)
	if err != nil {
		return err
	}
	return s.lockRecord(ctx, "approval", id, func() error {
		if approval, err := s.approval(id); err != nil || approval != nil {
			return err
		}
		body, err := fsidentity.ReadMarker(resolved, ProjectApprovalMarker)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		boundProject, anchor, err := parseAnyProjectAnchorBody(body)
		if err != nil || boundProject != id {
			return nil // not this review's marker: leave a stranger's file for 'coop approve' to explain
		}
		return fsidentity.Retire(s.projectAnchorBinding(resolved, id, anchor))
	})
}

// The digest is keyed: a public value cannot be replayed as owner consent, and
// a project rebound to another directory produces a different view.
func (s *Store) approvalReviewDigest(resolved string, before, after *Approval) (string, error) {
	view := struct {
		Project string    `json:"project"`
		Before  *Approval `json:"before"`
		After   *Approval `json:"after"`
	}{Project: resolved, Before: before, After: after}
	data, err := json.Marshal(view)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, s.key)
	_, _ = mac.Write([]byte("network-approval-review-v3\x00"))
	_, _ = mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

func copyApproval(value *Approval) *Approval {
	if value == nil {
		return nil
	}
	data, _ := json.Marshal(value)
	var copy Approval
	_ = json.Unmarshal(data, &copy)
	return &copy
}

// Approve is a host operation. It never rereads repository configuration: the
// caller passes back the exact rules it displayed plus the review digest, and
// a changed pending request or stored approval fails with ErrApprovalChanged.
func (s *Store) Approve(ctx context.Context, project string, mode egress.Mode, requests []egress.Rule, bundles []egress.Bundle, services map[string]string, secrets project.Secrets, ssh []SSHGrant, digest string) error {
	if !randid.IsHex(digest, 64) {
		return errors.New("network approval requires the digest of a current review")
	}
	review, selected, err := s.reviewApproval(project, mode, requests, bundles, services, secrets, ssh, false)
	if errors.Is(err, errProjectAnchorTransition) {
		return ErrApprovalChanged
	}
	if err != nil {
		return err
	}
	if !hmac.Equal([]byte(review.Digest), []byte(digest)) {
		return ErrApprovalChanged
	}
	err = s.lockRecord(ctx, "approval", review.After.ProjectID, func() error {
		current, _, err := s.reviewApproval(project, mode, requests, bundles, services, secrets, ssh, false)
		if errors.Is(err, errProjectAnchorTransition) {
			return ErrApprovalChanged
		}
		if err != nil {
			return err
		}
		if !hmac.Equal([]byte(current.Digest), []byte(digest)) {
			return ErrApprovalChanged
		}
		if err := s.checkBundles(selected); err != nil {
			return fmt.Errorf("check reviewed bundles: %w", err)
		}
		data, err := json.Marshal(current.After)
		if err != nil {
			return err
		}
		if err := s.publish(approvalRecord(current.After.ProjectID), data, true); err != nil {
			return fmt.Errorf("publish reviewed approval: %w", err)
		}
		// An explicit fresh approval is the ONE thing that lifts a withdrawal —
		// including an approval of an unchanged or empty request, which is how a
		// project with nothing left in its YAML gets moving again.
		if err := s.removeRecord(withdrawalRecord(current.After.ProjectID)); err != nil {
			return fmt.Errorf("clear network withdrawal: %w", err)
		}
		return s.intactAuthority()
	})
	if err != nil {
		return err
	}
	// Only once the approval is durable: a running editor session that sees the new generation
	// admits again and reads this approval.
	if err := s.announceApprovalChange(ctx); err != nil {
		return err
	}
	return nil
}

// CanonicalSecrets is the form an approval stores box.secrets in: every line in canonical text,
// sorted and unique per name, and nil for none. A line Coop cannot read is an error.
func CanonicalSecrets(secrets map[string][]string) (map[string][]string, error) {
	if len(secrets) == 0 {
		return nil, nil
	}
	out := make(map[string][]string, len(secrets))
	for name, lines := range secrets {
		if len(lines) == 0 {
			return nil, fmt.Errorf("box.secrets.%s lists no requests", name)
		}
		canonical := make([]string, 0, len(lines))
		for _, text := range lines {
			line, err := egress.ParseRequestLine(text)
			if err != nil {
				return nil, fmt.Errorf("box.secrets.%s line %q %w", name, text, err)
			}
			canonical = append(canonical, line.String())
		}
		slices.Sort(canonical)
		out[name] = slices.Compact(canonical)
	}
	return out, nil
}

// SecretsDigest identifies a box.secrets block by its canonical lines and its optional names; "" for
// none. A filtered capture carries it so a supervisor sees a change that alters only the secrets. A
// block with no optional secret hashes its lines alone, as it did before optional existed.
func SecretsDigest(secrets project.Secrets) string {
	canonical, err := CanonicalSecrets(secrets.Requests())
	if err != nil || len(canonical) == 0 {
		return ""
	}
	data, _ := json.Marshal(canonical)
	if optional := secrets.Optional(); len(optional) != 0 {
		data, _ = json.Marshal(struct {
			Requests map[string][]string `json:"requests"`
			Optional []string            `json:"optional"`
		}{canonical, optional})
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// canonicalOptional reports whether optional is the form an approval stores the optional secret names
// in: sorted, unique, nil for none, and each one a secret the approval names.
func canonicalOptional(optional []string, secrets map[string][]string) bool {
	if optional != nil && len(optional) == 0 {
		return false
	}
	for i, name := range optional {
		if _, ok := secrets[name]; !ok || i > 0 && optional[i-1] >= name {
			return false
		}
	}
	return true
}

// approvedServices keeps the reviewed definitions of direct services and their
// dependencies whenever at least one service rule exists. The extra definitions
// pin startup only; the rules remain the complete network grant set.
func approvedServices(rules []egress.Rule, digests map[string]string) (map[string]string, error) {
	hasServiceRule := false
	for _, rule := range rules {
		name := rule.To.Service
		if name == "" {
			continue
		}
		hasServiceRule = true
		digest := digests[name]
		if !randid.IsHex(digest, 64) {
			return nil, errors.New("approving the Compose service " + name + " requires the digest of its reviewed definition")
		}
	}
	if !hasServiceRule {
		return nil, nil
	}
	out := make(map[string]string, len(digests))
	for name, digest := range digests {
		if !randid.IsHex(digest, 64) {
			return nil, errors.New("approving the Compose service " + name + " requires the digest of its reviewed definition")
		}
		out[name] = digest
	}
	return out, nil
}

// PriorApproval is the approval a review of this project starts from. It only decides what a review
// proposes and shows; Approve publishes the reviewed After alone.
func (s *Store) PriorApproval(project string) (*Approval, error) { return s.Approval(project) }
