package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/acpctl"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/ui"
)

// maxHeldNames is how many files a sync notice names before it counts the rest.
const maxHeldNames = 5

// syncNotices decides what a thread hears about files that stopped syncing.
type syncNotices struct {
	seen    map[box.HeldFile]bool // held at the previous check
	told    map[box.HeldFile]bool
	stopped bool // told that sync as a whole stopped
	skipped map[string]bool
}

// without names, once per thread, the folders and files the agent does not
// get because co:op could not read a folder.
func (n *syncNotices) without(folders, files []string, unignored func([]box.HeldFile) []box.HeldFile, holders func([]string) []box.LinkHolder) string {
	fresh := func(names []string) []string {
		return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return n.skipped[name] })
	}
	folders, files = fresh(folders), fresh(files)
	if len(folders)+len(files) == 0 {
		return ""
	}
	if n.skipped == nil {
		n.skipped = map[string]bool{}
	}
	for _, name := range slices.Concat(folders, files) {
		n.skipped[name] = true
	}
	list := func(names []string) string {
		text := "\n"
		for i, name := range names {
			if i == maxHeldNames {
				return text + fmt.Sprintf("\n- and %d more", len(names)-i)
			}
			text += "\n- " + acpctl.MarkdownText("“"+ui.SafeInline(name)+"”")
		}
		return text
	}
	var blocks []string
	if len(folders) > 0 {
		blocks = append(blocks, acpctl.ProblemText(acpctl.Problem{
			Title:  "The agent works without some folders.",
			Detail: "co:op cannot read these folders, and Git ignores them:",
		})+list(folders))
	}
	if len(files) > 0 {
		// Build output can fill the list, so files Git does not ignore go first.
		held := make([]box.HeldFile, len(files))
		for i, name := range files {
			held[i].Path = name
		}
		first := map[string]bool{}
		for _, file := range unignored(held) {
			first[file.Path] = true
		}
		slices.SortStableFunc(files, func(a, b string) int {
			switch {
			case first[a] == first[b]:
				return 0
			case first[a]:
				return -1
			}
			return 1
		})
		blocks = append(blocks, acpctl.ProblemText(acpctl.Problem{
			Title:  fmt.Sprintf("Files the agent did not get: %d.", len(files)),
			Detail: "Each of these files has another hard link that co:op cannot find. It may be a hidden file in a folder co:op cannot read:",
		})+list(files))
		if found := holders(files); len(found) > 0 {
			var rows []string
			for _, h := range found {
				rows = append(rows, "- "+acpctl.MarkdownText(fmt.Sprintf("“%s” holds %d of them.", ui.SafeInline(h.Folder), h.Files)))
			}
			blocks = append(blocks, strings.Join(rows, "\n")+"\n\n"+acpctl.MarkdownText(box.PrivateFolderFact))
		}
	}
	return strings.Join(blocks, "\n\n")
}

// next returns the notice for one check, or "". A file must be held at two
// checks in a row, so a save that settles by itself is never announced, and
// it is announced once until it syncs again.
func (n *syncNotices) next(held []box.HeldFile, stopped error, unignored func([]box.HeldFile) []box.HeldFile) string {
	if stopped != nil {
		if n.stopped {
			return ""
		}
		n.stopped = true
		return acpctl.ProblemText(acpctl.Problem{
			Title:  "Files stopped syncing with this agent.",
			Detail: "co:op cannot read the project and the agent's copy: " + ui.SafeInline(stopped.Error()) + ". It keeps trying.",
		})
	}
	resumed := ""
	if n.stopped {
		n.stopped = false
		resumed = "Files sync with this agent again."
	}
	seen, told := map[box.HeldFile]bool{}, map[box.HeldFile]bool{}
	var fresh []box.HeldFile
	for _, file := range held {
		seen[file] = true
		switch {
		case n.told[file]:
			told[file] = true
		case n.seen[file]:
			fresh = append(fresh, file)
			told[file] = true
		}
	}
	n.seen, n.told = seen, told
	if len(fresh) > 0 {
		fresh = unignored(fresh)
	}
	if notice := heldFilesNotice(fresh); resumed == "" || notice != "" {
		return notice // which files still differ says more than that sync works
	}
	return resumed
}

func heldFilesNotice(files []box.HeldFile) string {
	if len(files) == 0 {
		return ""
	}
	text := acpctl.ProblemText(acpctl.Problem{
		Title:  "Some files stopped syncing.",
		Detail: "The agent has a different version of these files than your project:",
	}) + "\n"
	conflict := false
	for i, file := range files {
		conflict = conflict || file.Conflict()
		if i < maxHeldNames {
			text += "\n- " + acpctl.MarkdownText(fmt.Sprintf("“%s” %s", ui.SafeInline(file.Path), file.Reason))
		}
	}
	if more := len(files) - maxHeldNames; more > 0 {
		text += fmt.Sprintf("\n- and %d more", more)
	}
	if conflict {
		text += "\n\n" + acpctl.MarkdownText("co:op kept both versions of a file that changed on both sides. To keep the agent's, undo your change to it. To keep yours, ask the agent to undo its change.")
	}
	return text
}

func recoveredSavesNotice(saves []error) string {
	if len(saves) == 0 {
		return ""
	}
	return acpctl.ProblemText(acpctl.Problem{
		Title:  "co:op kept extra copies after a save.",
		Detail: ui.SafeInline(errors.Join(saves...).Error()),
	})
}

func (s *editorSession) heldFiles(ctx context.Context, n *syncNotices) string {
	s.mu.Lock()
	owner := s.owner
	s.mu.Unlock()
	if owner == nil {
		return "" // between checkouts: the next one compares every file again
	}
	if text := recoveredSavesNotice(owner.TakeRecoveredSaves()); text != "" {
		return text
	}
	folders, files := owner.SkippedFiles()
	unignored := func(files []box.HeldFile) []box.HeldFile { return owner.Unignored(ctx, files) }
	if text := n.without(folders, files, unignored, func(files []string) []box.LinkHolder { return owner.LinkHolders(ctx, files) }); text != "" {
		return text // the next check reports the rest
	}
	held, stopped := owner.HeldFiles()
	if held == nil && stopped != nil {
		return ""
	}
	return n.next(held, stopped, unignored)
}

// watchHeldFiles tells the thread which files stopped syncing. The watcher
// records them in memory, so a check costs nothing while all is well.
func (s *editorSession) watchHeldFiles(ctx context.Context, ctrl *acpctl.Control) {
	var notices syncNotices
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			ctrl.Notify(s.heldFiles(ctx, &notices))
		}
	}
}
