package networkstate

import (
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/forkspace"
)

// The project ID always belongs to the checkout, even when its network
// policy comes from the main repository. Never publish a second grant.
type networkPolicy struct {
	id        string
	approval  *Approval
	withdrawn bool
	drift     *PendingApproval
	inherited bool
}

func (s *Store) networkPolicy(project string) (networkPolicy, error) {
	if err := s.authorityAvailable(); err != nil {
		return networkPolicy{}, err
	}
	id, canonical, _, err := s.projectIdentity(project)
	if err != nil {
		return networkPolicy{}, err
	}
	approval, err := s.approval(id)
	if err != nil {
		return networkPolicy{}, err
	}
	withdrawn, err := s.withdrawn(id)
	if err != nil {
		return networkPolicy{}, err
	}
	p := networkPolicy{id: id, approval: approval, withdrawn: withdrawn, drift: s.checkDirectory(approval, canonical)}
	if approval != nil || withdrawn || p.drift != nil {
		return p, nil
	}

	parent := forkspace.WorktreeParent(canonical)
	if parent == "" {
		return p, nil
	}
	parentID, root, _, err := s.projectIdentity(parent)
	if err != nil {
		return p, err
	}
	a, err := s.approval(parentID)
	// API secrets and SSH signing require a decision in this checkout.
	if err != nil || a == nil || len(a.Secrets) != 0 || len(a.SSH) != 0 || s.checkDirectory(a, root) != nil {
		return p, err
	}
	if revoked, err := s.withdrawn(parentID); err != nil || revoked {
		return p, err
	}
	p.approval, p.inherited = a, true
	return p, nil
}

// Compare the project's own request, without overrides that bypass the
// comparison for a single run. An omitted mode must never inherit open.
func (s *Store) admissionPolicy(project string, input Admission) (networkPolicy, error) {
	p, err := s.networkPolicy(project)
	if err != nil || !p.inherited {
		return p, err
	}
	input.InvocationMode, input.HostPreference = nil, nil
	if input.ProjectMode == nil {
		mode := egress.Filtered
		input.ProjectMode = &mode
	}
	pending, err := input.pendingApproval(p.approval)
	if pending != nil {
		p.approval = nil
	}
	return p, err
}

// ServiceApproval supplies the reviewed Compose digests for service grants
// already admitted into a capture. Check the registration again at startup.
func (s *Store) ServiceApproval(project string, grants []egress.Grant) (*Approval, error) {
	p, err := s.networkPolicy(project)
	if err != nil {
		return nil, err
	}
	if p.drift != nil {
		return nil, p.drift
	}
	// A digest can belong to a startup dependency with no network grant.
	// Require coverage of the actual service ports. Operator-only rules
	// are separate from the project's approval.
	var requested []egress.Rule
	for _, grant := range grants {
		for _, origin := range grant.Origins {
			if origin.Kind == "project" && grant.Rule.To.Service != "" {
				requested = append(requested, grant.Rule)
				break
			}
		}
	}
	if p.withdrawn || (p.inherited && len(requested) == 0) {
		p.approval = nil
	}
	if _, err := checkRequestEnvelope(p.approval, requested); err != nil {
		return nil, err
	}
	return p.approval, nil
}
