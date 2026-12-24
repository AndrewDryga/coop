package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// An interrupted update-ref may already have succeeded. Only finish the
// index for that tip. A retry must never perform the ref update itself.
type setupPublication struct {
	Request, Checkout, Branch, Parent, Tip, Index string
	Update                                        forkspace.ReviewedIndexUpdate
	Paths                                         []string
	Notices                                       []initNoticeJSON
}

// Bind the original choices before setup adds its derived defaults. The
// format used to display the answer does not change the approval.
func (p initPreview) publicationKey(c initChoices) string {
	b, _ := json.Marshal([]any{p.apply, p.commitDigest, p.sign, p.toolVersions,
		c.stack, c.langs, c.agentDirs, c.services, c.gitInit, c.pinTools, c.addInstructions})
	return fmt.Sprintf("%x.json", sha256.Sum256(b))
}

var errSetupRefUncertain = errors.New("the Git client did not confirm the branch update. Check git --no-optional-locks status before retrying the original command")

const setupPublicationLimit = 4 << 20

// The record lives outside all box and service mounts. The ref authority
// lock serializes creation, recovery and removal, never an interactive prompt.
func (r setupPublication) save(root *os.Root, fresh bool) error {
	b, err := json.Marshal(r)
	if err != nil || len(b) > setupPublicationLimit {
		return errors.Join(errors.New("cannot record the setup commit for recovery"), err)
	}
	f, tmp, err := forkspace.CreateTempIn(root, ".pending-")
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	// A new terminal confirmation can supersede an interrupted intent.
	// A repeated digest alone never authorizes another branch move.
	if fresh {
		err = root.Rename(tmp, r.Request)
	} else {
		err = forkspace.PublishNoReplace(root, tmp, r.Request)
	}
	if err != nil {
		return err
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// There may be no setup changes left to rediscover after the branch moves.
// Check the exact request before re-planning or listing uncommitted files.
func (a *app) recoverSetup(repo, request string) (*setupPublication, error) {
	root, err := forkspace.OpenStateRoot(repo, "setup", false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	release, err := tasks.LockRefAuthority(a.cfg, repo)
	if err != nil {
		return nil, err
	}
	defer release()
	data, err := forkspace.ReadRecordIn(root, request, "pending setup commit", setupPublicationLimit)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r setupPublication
	if err := json.Unmarshal(data, &r); err != nil || r.Request != request || !forkspace.ValidObjectID(r.Tip) ||
		(r.Parent != "" && r.Parent != r.Update.Before) || r.Checkout == "" || r.Index == "" {
		return nil, errors.New("cannot verify the pending setup commit")
	}
	want := setupBase{branch: r.Branch, head: r.Tip, identity: r.Checkout}
	if !want.current(repo) {
		return nil, fmt.Errorf("%w. Check git --no-optional-locks status and commit %s. To review a new commit, run coop init --commit in a terminal", errSetupCheckoutChanged, shortCommitID(r.Tip))
	}
	if err := r.verify(repo); err != nil {
		return nil, err
	}
	ctx := context.Background()
	done, err := r.Update.Applied(ctx, repo, r.Paths)
	if err != nil {
		return &r, err
	}
	if !done {
		if err := r.Update.Resume(ctx, repo, r.Index, func() bool { return *currentSetupBase(repo) == want }); err != nil {
			return &r, err
		}
	}
	if !want.current(repo) {
		return &r, errSetupCheckoutChanged
	}
	return &r, root.Remove(request)
}

func (p initPreview) retryAdvice() string {
	if p.commitChanges {
		return "Retry the original coop init --apply command."
	}
	command := "coop init --commit " + p.commitDigest
	if p.toolVersions {
		command += " --tool-versions"
	}
	if p.sign {
		command += " --sign"
	}
	return "Retry the index update: " + command
}

// Check the recorded delta against the immutable commit, including the
// empty starting tree on a first commit. Never replay paths independently.
func (r setupPublication) verify(repo string) error {
	invalid := errors.New("the pending setup files do not match the published commit")
	commit, err := readSignedContent(repo, r.Tip)
	if err != nil || commit.tree != r.Update.After {
		return invalid
	}
	if r.Parent == "" {
		empty, err := forkspace.GitOutErr(repo, "hash-object", "-t", "tree", "--stdin")
		if err != nil || len(commit.parents) != 0 || r.Update.Before != empty {
			return invalid
		}
	} else if !slices.Equal(commit.parents, []string{r.Parent}) || r.Update.Before != r.Parent {
		return invalid
	}
	diff, err := forkspace.GitOutput(repo, "diff-tree", "-r", "-z", "--no-renames", "--name-only", r.Update.Before, r.Update.After, "--")
	if err != nil || diff == "" || !slices.Equal(r.Paths, strings.Split(strings.TrimSuffix(diff, "\x00"), "\x00")) {
		return invalid
	}
	return nil
}
