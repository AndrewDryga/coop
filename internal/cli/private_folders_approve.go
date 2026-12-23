package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/ui"
)

const (
	shareFoldersFlag     = "--share-folders"
	shareFoldersPrompt   = "Allow boxes to read and write the computer's copies of these folders?"
	shareFoldersApproved = "Folder access approved for new boxes"
)

// Keep both sets in the digest, even when the same parent is being shared.
// Narrowing a cover to a different child changes what the box can see.
type folderReviewJSON struct {
	Previous  []string `json:"previous"`
	Requested []string `json:"requested"`
	Share     []string `json:"share"`
	Display   []string `json:"display"`
}

func folderReviewDocument(r *box.PrivateFolderReview) *folderReviewJSON {
	if r == nil {
		return nil
	}
	d := &folderReviewJSON{Previous: r.Previous, Requested: append([]string{}, r.Requested...), Share: r.Shared}
	for _, folder := range r.Shared {
		d.Display = append(d.Display, "Share  "+ui.SafeInline(folder))
	}
	for _, folder := range r.Requested {
		d.Display = append(d.Display, "Keep private  "+ui.SafeInline(folder))
	}
	return d
}

func approvePrivateFolders(ctx context.Context, w io.Writer, repo string, confirm func(string) bool) (int, error) {
	p, err := project.Load(repo)
	if err != nil {
		return 0, nil
	} // the access review reports invalid project settings
	r, err := box.ReviewPrivateFolders(repo, p.Box.Private)
	if err != nil {
		return 1, err
	}
	if len(r.Shared) == 0 {
		return 0, nil
	}
	fmt.Fprintln(w, "Private folders (box.private in "+project.File+")")
	for _, line := range folderReviewDocument(&r).Display {
		fmt.Fprintln(w, "  "+line)
	}
	if !confirm(shareFoldersPrompt) {
		ui.Note("The folders stay private.")
		return 1, nil
	}
	if err := r.Approve(ctx); err != nil {
		return 1, err
	}
	ui.OK("%s", shareFoldersApproved)
	return 0, nil
}
