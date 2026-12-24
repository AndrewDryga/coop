package forkspace

import (
	"context"
	"errors"
)

// ReviewedIndexUpdate applies the delta between two already reviewed trees
// to the live index. Callers own ref publication. Apply checks staging
// under the index lock, never across a prompt or signer.
type ReviewedIndexUpdate struct {
	Before, After string
}

func (u ReviewedIndexUpdate) command() ([]string, error) {
	if !ValidObjectID(u.Before) || !ValidObjectID(u.After) {
		return nil, errors.New("invalid reviewed tree identity")
	}
	return []string{"read-tree", "--no-sparse-checkout", "--no-recurse-submodules", "-i", "-m", u.Before, u.After}, nil
}

// Check uses a disposable index snapshot. An unrelated staging change does
// not make the remaining selection stale. Apply repeats Git's check.
func (u ReviewedIndexUpdate) Check(ctx context.Context, repo string) error {
	args, err := u.command()
	if err != nil {
		return err
	}
	_, err = ObserveGit(ctx, repo, append([]string{"read-tree", "--dry-run"}, args[1:]...)...)
	return err
}
