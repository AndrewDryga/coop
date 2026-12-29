package networkstate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/AndrewDryga/coop/internal/fsidentity"
	"github.com/AndrewDryga/coop/internal/randid"
)

const ProjectApprovalMarker = ".coop-network-approval"

var projectAnchorRE = regexp.MustCompile(`^[0-9a-f]{32}$`)

var errProjectAnchorTransition = errors.New("project identity needs an exclusive transition")

func newProjectAnchor() string { return randid.Hex(16) }

func projectAnchorName(projectID, anchor string) string {
	return "project-" + projectID + "-" + anchor + ".anchor"
}

func projectAnchorBody(projectID, anchor string) []byte {
	return []byte("coop-network-approval-v3\n" + projectID + "\n" + anchor + "\n")
}

var projectMarkerBodyRE = regexp.MustCompile(`\Acoop-network-approval-v3\n[0-9a-f]{64}\n[0-9a-f]{32}\n\z`)

// IsProjectMarkerBody reports whether content is exactly what Coop writes in a project's approval
// marker: a format line and two IDs, with room for nothing else.
func IsProjectMarkerBody(content string) bool { return projectMarkerBodyRE.MatchString(content) }

func (s *Store) projectAnchorBinding(project, projectID, anchor string) fsidentity.Binding {
	return fsidentity.Binding{RootPath: project, MarkerName: ProjectApprovalMarker, AnchorRoot: s.root,
		AnchorName: projectAnchorName(projectID, anchor), Body: projectAnchorBody(projectID, anchor)}
}

// markerRecovery is the guarded way out of a checkout marker coop cannot use: look before removing.
const markerRecovery = "inspect it with 'ls -l -- ./.coop-network-approval', remove it with 'rm -- ./.coop-network-approval' only if it is safe to do so, then run 'coop approve' again"

// staleOwnMarker is whether the project's marker is a file exactly as Coop writes one that nothing
// else links to. A marker in use shares its file with the private anchor of the store that made it,
// so one link means that anchor is gone, with its store, or was never on this computer. Any doubt
// counts as not stale.
func staleOwnMarker(project string) bool {
	body, err := fsidentity.ReadMarker(project, ProjectApprovalMarker)
	if err != nil || !IsProjectMarkerBody(string(body)) {
		return false
	}
	info, err := os.Lstat(filepath.Join(project, ProjectApprovalMarker))
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1
}

// anchorGone is whether this store holds no anchor of that name. Any doubt counts as held.
func (s *Store) anchorGone(projectID, anchor string) bool {
	_, err := s.root.Lstat(projectAnchorName(projectID, anchor))
	return errors.Is(err, os.ErrNotExist)
}

// ensureProjectAnchor creates no network grant. It prepares (or reuses after an interrupted or
// cancelled review) the unforgeable directory binding whose random name is included in the review
// digest. Only publishing an Approval turns that binding into authority.
func (s *Store) ensureProjectAnchor(project, projectID string, allowTransition bool, prior *Approval) (string, error) {
	// A marker written in place writes through to the private anchor that shares its inode, and
	// then neither proves anything. This project's approval names that anchor, so the pair is known
	// to be this checkout's own: it goes by identity first, and a fresh one is made below as for a
	// checkout with no marker. A marker that is some other file stays, for the checks below.
	altered, err := s.priorAnchorAltered(project, prior)
	if err != nil {
		return "", err
	}
	if altered {
		if !allowTransition {
			return "", errProjectAnchorTransition
		}
		if err := s.retireProjectAnchor(project, prior); err != nil {
			return "", fmt.Errorf("retire overwritten project identity: %w", err)
		}
	}
	body, err := fsidentity.ReadMarker(project, ProjectApprovalMarker)
	switch {
	case err == nil:
		boundProject, anchor, parseErr := parseAnyProjectAnchorBody(body)
		if parseErr != nil {
			return "", errors.New("this folder's network approval marker is not in co:op's format; " + markerRecovery)
		}
		if prior == nil && s.anchorGone(boundProject, anchor) && staleOwnMarker(project) {
			// The marker names an anchor this store does not hold, and the store holds no approval
			// for this folder: Coop's state folder was removed, or the checkout came from another
			// computer. Nothing here can be granted or retired through it, so an explicit approval
			// replaces it as it would create one for a fresh checkout. A marker whose anchor this
			// store does hold is a copy of another checkout's, and one with a second link belongs to
			// another store that still holds its anchor: both still stop below.
			if !allowTransition {
				return "", errProjectAnchorTransition
			}
			if err := os.Remove(filepath.Join(project, ProjectApprovalMarker)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("remove this folder's unused network approval marker: %w; "+markerRecovery, err)
			}
		} else if boundProject != projectID {
			if !allowTransition {
				return "", errProjectAnchorTransition
			}
			// Moving a checkout moves its marker but changes the path-keyed project id. An explicit
			// approval is the safe re-enrollment point, but only the exact old hardlink pair proves
			// this is a move. A copied marker must never be allowed to retire another project's anchor.
			oldBinding := s.projectAnchorBinding(project, boundProject, anchor)
			root, openErr := fsidentity.Open(oldBinding)
			if openErr != nil {
				return "", errors.New("this folder's network approval marker came from another checkout, as after a copy; " + markerRecovery)
			}
			if closeErr := root.Close(); closeErr != nil {
				return "", closeErr
			}
			if err := fsidentity.Retire(oldBinding); err != nil {
				return "", fmt.Errorf("retire moved project network identity: %w", err)
			}
		} else {
			root, openErr := fsidentity.Open(s.projectAnchorBinding(project, projectID, anchor))
			if openErr != nil {
				return "", errors.New("this folder's network approval marker is not the file co:op made for it, as after a copy; " + markerRecovery)
			}
			if closeErr := root.Close(); closeErr != nil {
				return "", closeErr
			}
			return anchor, nil
		}
	case errors.Is(err, os.ErrNotExist):
		if !allowTransition {
			return "", errProjectAnchorTransition
		}
		// Fresh checkout: create the non-authoritative pair below.
	default:
		return "", fmt.Errorf("this folder's network approval marker cannot be read: %w; "+markerRecovery, err)
	}
	if allowTransition && prior != nil && prior.Version == networkApprovalVersion {
		// At this point the current path has no marker: it was absent, or the exact marker from a
		// moved checkout was retired above. Retire the invalid approval's private half BEFORE a
		// replacement marker is created. A crash here leaves the old grant invalid and retryable;
		// doing this after Create would mistake the replacement marker for an interrupted old one.
		if err := s.retireProjectAnchor(project, prior); err != nil {
			return "", fmt.Errorf("retire replaced project identity: %w", err)
		}
	}
	anchor := newProjectAnchor()
	root, err := fsidentity.Create(s.projectAnchorBinding(project, projectID, anchor))
	if err != nil {
		return "", fmt.Errorf("anchor project network approval: %w", err)
	}
	if err := root.Close(); err != nil {
		_ = fsidentity.Retire(s.projectAnchorBinding(project, projectID, anchor))
		return "", err
	}
	return anchor, nil
}

func parseAnyProjectAnchorBody(body []byte) (string, string, error) {
	lines := strings.Split(string(body), "\n")
	if len(lines) != 4 || lines[0] != "coop-network-approval-v3" || !randid.IsHex(lines[1], 64) ||
		lines[3] != "" || !projectAnchorRE.MatchString(lines[2]) {
		return "", "", errors.New("reserved network approval marker does not have co:op's expected shape")
	}
	return lines[1], lines[2], nil
}

// ProjectMarkerInfo proves only the pending or approved filesystem binding,
// not a network grant. Mount admission uses it to recognize the one intentional
// shared inode in a project without trusting a marker's name or writable bytes.
func (s *Store) ProjectMarkerInfo(project string) (os.FileInfo, error) {
	if err := s.intactAuthority(); err != nil {
		return nil, err
	}
	id, err := s.projectID(project)
	if err != nil {
		return nil, err
	}
	body, err := fsidentity.ReadMarker(project, ProjectApprovalMarker)
	if err != nil {
		return nil, err
	}
	markerID, anchor, err := parseAnyProjectAnchorBody(body)
	if err != nil || markerID != id {
		return nil, errors.Join(errors.New("network marker is not bound to this project — review it with 'coop approve'"), err)
	}
	return fsidentity.MarkerInfo(s.projectAnchorBinding(project, id, anchor))
}

func (s *Store) validateProjectAnchor(project string, approval *Approval) error {
	if approval == nil || approval.Version != networkApprovalVersion || !projectAnchorRE.MatchString(approval.ProjectAnchor) {
		return errors.New("network approval has no current project anchor")
	}
	root, err := fsidentity.Open(s.projectAnchorBinding(project, approval.ProjectID, approval.ProjectAnchor))
	if err != nil {
		return err
	}
	return root.Close()
}

func (s *Store) retireProjectAnchor(project string, approval *Approval) error {
	if approval == nil || approval.Version != networkApprovalVersion ||
		!projectAnchorRE.MatchString(approval.ProjectAnchor) {
		return nil
	}
	// Once the private anchor is gone nothing of this pair is left, whatever marker the checkout
	// holds now: a review since may have put a fresh pending pair there.
	if _, err := s.root.Lstat(projectAnchorName(approval.ProjectID, approval.ProjectAnchor)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	binding := s.projectAnchorBinding(project, approval.ProjectID, approval.ProjectAnchor)
	// This approval names the anchor and its bytes, and Coop writes them once, so other bytes came
	// through the checkout's marker. They prove nothing, and the pair goes by identity: retiring it
	// by its bytes would fail on every retry and leave the checkout unable to be approved again.
	altered, err := fsidentity.Altered(binding)
	if err != nil {
		return err
	}
	if altered {
		return fsidentity.Discard(binding)
	}
	return fsidentity.Retire(binding)
}

// priorAnchorAltered reports whether the anchor of this project's own approval was written through
// its marker (fsidentity.Altered). A review then has to retire it before anything else.
func (s *Store) priorAnchorAltered(project string, prior *Approval) (bool, error) {
	if prior == nil || prior.Version != networkApprovalVersion || !projectAnchorRE.MatchString(prior.ProjectAnchor) {
		return false, nil
	}
	return fsidentity.Altered(s.projectAnchorBinding(project, prior.ProjectID, prior.ProjectAnchor))
}
