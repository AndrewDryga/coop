package forkctl

import (
	"context"
	"errors"
	"os"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

// Ordinary review fetched the fork's commits into the project. An isolated
// review leaves no ref there. Read its original commits through the trusted
// observation view, without re-running checks or touching an agent's files.
func reviewObjects(repo, ws, name string) (dir, base, tip string, err error) {
	identity, isolated, err := isolatedForkIdentity(repo, name)
	if err != nil {
		return "", "", "", err
	}
	if !isolated {
		tip, err = reviewForkTip(repo, "review/"+name)
		if err != nil {
			return "", "", "", err
		}
		base = forkOwnBase(repo, "refs/heads/review/"+name)
		if base == "" {
			base, err = observed(repo, "merge-base", "HEAD", tip)
		}
		return repo, base, tip, err
	}
	if err := forkspace.ValidateGenerationWorkspace(repo, identity); err != nil {
		return "", "", "", err
	}
	if err := forkspace.ValidateIndependentGit(ws); err != nil {
		return "", "", "", err
	}
	parent, err := captureIsolatedReviewBase(repo)
	if err != nil {
		return "", "", "", err
	}
	base, _, err = isolatedSourceBoundary(repo, identity, parent.Head)
	if err != nil {
		return "", "", "", err
	}
	tip, err = observed(ws, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || !forkspace.ValidObjectID(tip) || !forkspace.ValidObjectID(base) {
		return "", "", "", errors.New("cannot read the isolated fork's review range")
	}
	_, err = observed(ws, "merge-base", "--is-ancestor", base, tip)
	return ws, base, tip, err
}

// ReadForkObject writes a single raw blob or the desktop's body-NUL-patch
// protocol. Only committed changes in this fork's review are eligible.
func (c *Control) ReadForkObject(name, kind, id string) (int, error) {
	if !forkspace.ValidExistingName(name) {
		return 2, InvalidForkName(name, "coop fork review")
	}
	if !forkspace.ValidObjectID(id) {
		return 2, &ui.UsageError{Headline: "Choose a full Git object ID from the fork review"}
	}
	repo, err := box.ResolveRepo(c.cfg.RepoOverride)
	if err != nil {
		return 1, err
	}
	ws, refusal := ForkWorkspace(repo, name)
	if refusal != nil {
		return 2, refusal
	}
	dir, base, tip, err := reviewObjects(repo, ws, name)
	if err != nil {
		return 1, err
	}
	ctx := context.Background()
	if kind == "commit" {
		if err := forkspace.WriteReviewCommit(ctx, dir, base, tip, id, os.Stdout); err != nil {
			return 1, err
		}
		return 0, nil
	}
	if kind != "blob" {
		return 2, &ui.UsageError{Headline: "Choose a file version or commit from the fork review"}
	}
	if ui.IsTerminal(os.Stdout) {
		return 2, &ui.UsageError{
			Headline: "Redirect the file instead of printing it to a terminal",
			Rows:     [][2]string{{"Usage:", "coop fork review <name> --blob <full-id> > picture.png"}},
		}
	}
	data, err := forkspace.ReviewBlob(ctx, dir, base, tip, id, 16<<20)
	if err != nil {
		return 1, err
	}
	if _, err := os.Stdout.Write(data); err != nil {
		return 1, err
	}
	return 0, nil
}
