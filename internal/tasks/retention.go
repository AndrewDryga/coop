package tasks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/AndrewDryga/coop/internal/project"
)

// WithIdleLoop keeps a new loop from opening a ledger while it is retired.
// A running loop or an uncertain lock skips this project's pass.
func WithIdleLoop(repo string, visit func()) {
	f, err := lockLoopRun(repo, true, syscall.LOCK_SH|syscall.LOCK_NB)
	if err != nil {
		return
	}
	defer unlockLeaseFile(f)
	visit()
}

// Checkpoint keys, checkout names and run IDs can be mentioned anywhere in
// task notes. Also keep the run that last worked a task, even after release.
var retentionID = regexp.MustCompile(`checkout-[a-f0-9]{8}|acp-[a-f0-9]{16}|[a-f0-9]{32}|[a-f0-9]{16}`)

// RetainedReferences includes archived and custom queues. A task in one
// project can cite another project's run, so finish the whole scan first.
func RetainedReferences(ctx context.Context, repos, configured []string) (map[string]bool, error) {
	roots := map[string]string{}
	for _, repo := range repos {
		dirs, err := project.TaskDirs(repo)
		if err != nil {
			return nil, err
		}
		for _, rel := range append(dirs, configured...) {
			if filepath.IsLocal(rel) {
				roots[filepath.Join(repo, rel)] = repo
			}
			if filepath.IsAbs(rel) && strings.HasPrefix(filepath.Clean(rel), repo+string(filepath.Separator)) {
				roots[filepath.Clean(rel)] = repo
			}
		}
	}
	// An earlier --tasks can name a queue outside today's configuration.
	dir, err := leaseAuthorityRoot()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, entry := range entries {
		key, ok := strings.CutSuffix(entry.Name(), ".task.json")
		if !ok || !validLeaseKey(key) {
			continue
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var identity leaseIdentity
		ok, err = readLeaseRecord(entry.Name(), &identity)
		if err != nil {
			return nil, err
		}
		if !ok || identity.Version != leaseIdentityVersion || filepath.Clean(identity.Root) != identity.Root || leaseKeyOf(identity.Root, identity.TaskID) != key {
			continue
		}
		for _, repo := range repos {
			if strings.HasPrefix(identity.Root, repo+string(filepath.Separator)) {
				roots[identity.Root] = repo
				break
			}
		}
	}
	refs := map[string]bool{}
	states := append(slices.Clone(TaskStates), StateBacklog)
	for root, repo := range roots {
		refs[root] = true
		if err := requireRealFolders(repo, root); err != nil {
			return nil, err
		}
		items, err := readTree(root, states, states, false)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			refs[item.ID] = true
			if meta, ok := lastLeaseHolder(root, item.ID); ok && meta.RunID != "" {
				refs[meta.RunID] = true
			}
			if err := retainTaskFiles(repo, item.Dir, refs); err != nil {
				return nil, err
			}
		}
	}
	return refs, nil
}

func retainTaskFiles(repo, dir string, refs map[string]bool) error {
	root, err := openRootBelow(repo, dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, name := range []string{"task.md", "state.md", "log.md", "decision.md", "spec.md"} {
		data, err := ReadTaskMetadataFile(root, name)
		if errors.Is(err, os.ErrNotExist) && name != "task.md" {
			continue
		}
		if err != nil {
			return err
		}
		for _, id := range retentionID.FindAll(data, -1) {
			refs[string(id)] = true
		}
	}
	return nil
}
