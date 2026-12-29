package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsidentity"
	"github.com/AndrewDryga/coop/internal/networkstate"
)

// SnapshotForkApprovals is a host-only creation step, before the new checkout is published or
// mounted. It copies grants, never project requests, and is never called when reopening a fork.
func SnapshotForkApprovals(ctx context.Context, cfg *config.Config, parent, fork string) (err error) {
	parent, err = canonicalProjectDir(parent)
	if err != nil {
		return err
	}
	fork, err = canonicalProjectDir(fork)
	if err != nil {
		return err
	}
	if SameFolder(parent, fork) {
		return errors.New("approval snapshot requires a new fork directory")
	}
	exposed, err := networkExposureRoots(cfg, RunSpec{Repo: fork, PolicyRepo: parent})
	if err != nil {
		return err
	}
	root, err := NetworkStatePath()
	if err != nil {
		return err
	}
	store, err := networkstate.OpenExisting(root, exposed)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if store != nil {
		defer store.Close()
	}
	serviceRoot, err := serviceApprovalRoot()
	if err != nil {
		return err
	}
	if err := networkstate.CheckPathExposure(serviceRoot, exposed); err != nil {
		return err
	}
	// An approval may re-enroll a parent marker only under the exclusive side. Reading its
	// existing grants takes the shared side, alongside boxes already using that same identity.
	unlock, err := forkspace.LockServiceLaunch(ctx, parent, false)
	if err != nil {
		return err
	}
	defer unlock()
	undo, err := snapshotForkServiceApprovals(parent, fork, serviceRoot)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, undo())
		}
	}()
	if err := snapshotForkUses(parent, fork); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, retireForkUses(fork))
		}
	}()
	if err := snapshotProjectAccounts(parent, fork); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, retireProjectAccounts(fork))
		}
	}()
	if err := snapshotPrivateFolders(parent, fork); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, RetirePrivateFolders(fork))
		}
	}()
	if store == nil {
		return nil
	}
	if err := forkspace.ExcludeIfRepository(fork, "/"+networkstate.ProjectApprovalMarker); err != nil {
		return err
	}
	return store.SnapshotForkApprovals(ctx, parent, fork, FilteredProjectImageName(fork))
}

// RetireForkApprovals retires the host approvals a fork checkout holds, before Coop deletes it:
// its service and case-exposure approvals with their private anchor, its uses: record, and its
// network, build and image grants. Only what the checkout's own markers prove against their private anchors goes, so
// the parent's grants and any network withdrawal at the path stay. The caller holds the fork's
// lifecycle lock and has stopped its boxes and services. A failure keeps the checkout, whose
// markers are what a retry proves ownership with.
func RetireForkApprovals(ctx context.Context, parent, fork string, exposedRoots ...string) error {
	if _, err := os.Lstat(fork); errors.Is(err, os.ErrNotExist) {
		return nil // no checkout, so nothing left to prove ownership with
	}
	fork, err := canonicalProjectDir(fork)
	if err != nil {
		return err
	}
	parent, err = canonicalProjectDir(parent)
	if err != nil {
		return err
	}
	if SameFolder(parent, fork) {
		return errors.New("approval retirement requires a fork, not its parent")
	}
	exposed := append([]string{fork, parent}, exposedRoots...)
	serviceRoot, err := serviceApprovalRoot()
	if err != nil {
		return err
	}
	if err := networkstate.CheckPathExposure(serviceRoot, exposed); err != nil {
		return err
	}
	unlock, err := LockServiceLaunch(ctx, fork)
	if err != nil {
		return err
	}
	defer unlock()
	if err := retireForkServiceApprovals(fork, serviceRoot); err != nil {
		return err
	}
	if err := retireProjectAccounts(fork); err != nil {
		return err
	}
	if err := retireHiddenFiles(fork); err != nil {
		return err
	}
	if err := retireForkUses(fork); err != nil {
		return err
	}
	root, err := NetworkStatePath()
	if err != nil {
		return err
	}
	store, err := networkstate.OpenExisting(root, exposed)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer store.Close()
	return store.RetireForkApprovals(ctx, fork, FilteredProjectImageName(fork))
}

// snapshotForkUses copies the parent's uses: record to the fork: its overrides, its uses: grants with
// the times their ports were approved, and its mcp: digest. The digest and grants cover what was
// reviewed, so a fork whose project.yaml differs still asks. The producers coop up started stay the
// parent's to stop. A parent with no record leaves the fork none, so a reused fork pathname does not
// keep an earlier fork's.
func snapshotForkUses(parent, fork string) error {
	parent, err := ResolveRepo(parent)
	if err != nil {
		return err
	}
	if fork, err = ResolveRepo(fork); err != nil {
		return err
	}
	state, err := loadUsesState(parent)
	if err != nil {
		return err
	}
	state.Path, state.Started = fork, nil
	if state.Overrides == nil && state.Approved == nil && state.PortsApproved == nil && state.MCP == "" {
		return retireForkUses(fork)
	}
	if err := saveUsesState(state); err != nil {
		return fmt.Errorf("snapshot fork uses: and mcp: approvals: %w", err)
	}
	return nil
}

// retireForkUses removes a fork checkout's uses: record: its overrides and its uses: and mcp:
// approvals.
func retireForkUses(fork string) error {
	fork, err := ResolveRepo(fork)
	if err != nil {
		return err
	}
	file, err := usesStateFile(fork)
	if err != nil {
		return err
	}
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// retireHiddenFiles removes the record of what launches hid in a checkout, and its lock, so they do
// not outlive it and a later checkout at the same path does not inherit its file identities.
func retireHiddenFiles(repo string) error {
	path, err := hiddenFilesPath(repo)
	if err != nil {
		return err
	}
	for _, name := range []string{path, path + ".lock"} {
		if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// retireForkServiceApprovals removes the service and case-exposure approvals filed under the
// checkout's service anchor, then the anchor and its marker: an approval whose anchor is gone grants
// nothing, while an anchor whose approvals are gone would be a private link nothing collects.
func retireForkServiceApprovals(fork, root string) error {
	anchor, err := serviceApprovalAnchor(fork, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") || !entry.Type().IsRegular() {
			continue
		}
		path := filepath.Join(root, entry.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var approval ServiceApproval
		if json.Unmarshal(raw, &approval) != nil || approval.Anchor != anchor {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("retire fork service approval: %w", err)
		}
	}
	shares, err := ignoredShareRecord(anchor)
	if err != nil {
		return err
	}
	if err := os.Remove(shares); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tracked, err := trackedShareRecord(anchor)
	if err != nil {
		return err
	}
	if err := os.Remove(tracked); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	caseExposure, err := caseExposurePath(anchor)
	if err != nil {
		return err
	}
	if err := os.Remove(caseExposure); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("retire fork case-exposure approval: %w", err)
	}
	private, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer private.Close()
	if err := fsidentity.Retire(serviceAnchorBinding(fork, anchor, private)); err != nil {
		return fmt.Errorf("retire fork service approval identity: %w", err)
	}
	return nil
}

func snapshotForkServiceApprovals(parent, fork, root string) (undo func() error, err error) {
	undo = func() error { return nil }
	if _, err := os.Lstat(filepath.Join(fork, serviceApprovalMarker)); !errors.Is(err, os.ErrNotExist) {
		return undo, errors.Join(errors.New("new fork already has a service approval marker"), err)
	}
	anchor, err := serviceApprovalAnchor(parent, false)
	if errors.Is(err, os.ErrNotExist) {
		return undo, nil
	}
	if err != nil {
		return undo, err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return undo, err
	}
	var approvals []ServiceApproval
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(root, entry.Name()))
		if err != nil {
			return undo, err
		}
		var approval ServiceApproval
		if json.Unmarshal(raw, &approval) != nil || approval.Version != serviceApprovalVersion || approval.Anchor != anchor {
			continue
		}
		if entry.Name() != serviceApprovalKey(anchor, approval.File, approval.Digest)+".json" ||
			!filepath.IsLocal(approval.File) || len(approval.Images) == 0 || !validServiceImagePins(approval.Images) {
			return undo, errors.New("parent service approval is invalid")
		}
		approvals = append(approvals, approval)
	}
	// The case-exposure approval shares the service anchor. A record that grants the parent nothing
	// (UnapprovedCaseExposures reads it the same way) carries nothing either.
	var exposure *caseExposureApproval
	casePath, err := caseExposurePath(anchor)
	if err != nil {
		return undo, err
	}
	if raw, err := os.ReadFile(casePath); err == nil {
		var approved caseExposureApproval
		if json.Unmarshal(raw, &approved) == nil && approved.Version == 1 && approved.Anchor == anchor {
			exposure = &approved
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return undo, err
	}
	shared, err := readIgnoredShares(anchor)
	if err != nil {
		return undo, err
	}
	tracked, err := readTrackedShares(anchor)
	if err != nil {
		return undo, err
	}
	if len(approvals) == 0 && exposure == nil && len(shared) == 0 && len(tracked) == 0 {
		return undo, nil
	}
	forkAnchor, err := serviceApprovalAnchor(fork, true)
	if err != nil {
		return undo, err
	}
	var written []string
	undo = func() error {
		var errs []error
		for _, path := range written {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
		private, err := os.OpenRoot(root)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		defer private.Close()
		return errors.Join(append(errs, fsidentity.Retire(serviceAnchorBinding(fork, forkAnchor, private)))...)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, undo())
		}
	}()
	for _, approval := range approvals {
		// Paths are repository-relative. Image IDs, volume objects and the original Compose
		// digest stay exactly as reviewed; normal startup revalidates them against this fork.
		approval.Anchor, approval.Workspace = forkAnchor, fork
		key := serviceApprovalKey(forkAnchor, approval.File, approval.Digest)
		written = append(written, filepath.Join(root, key+".json"))
		if err := writeServiceApproval(root, key, approval); err != nil {
			return undo, fmt.Errorf("snapshot fork service approval: %w", err)
		}
	}
	if len(shared) != 0 {
		file, err := ignoredShareRecord(forkAnchor)
		if err != nil {
			return undo, err
		}
		written = append(written, file)
		if err := writePathList(file, shared); err != nil {
			return undo, err
		}
	}
	if len(tracked) != 0 {
		file, err := trackedShareRecord(forkAnchor)
		if err != nil {
			return undo, err
		}
		written = append(written, file)
		if err := writeTrackedShares(file, tracked); err != nil {
			return undo, err
		}
	}
	if exposure != nil {
		path, err := caseExposurePath(forkAnchor)
		if err != nil {
			return undo, err
		}
		data, err := json.Marshal(caseExposureApproval{Version: 1, Anchor: forkAnchor, Paths: exposure.Paths})
		if err != nil {
			return undo, err
		}
		written = append(written, path)
		if err := config.WriteFileAtomicMode(path, data, 0o600); err != nil {
			return undo, fmt.Errorf("snapshot fork case-exposure approval: %w", err)
		}
	}
	return undo, nil
}
