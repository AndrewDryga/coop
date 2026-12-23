package box

import (
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

// NoteGitChanges prints the Git state that changed while a box ran, on stderr like every note, so
// an editor session's protocol on stdout is untouched. No change prints nothing. Rows hold names
// a box wrote, so each goes through ui.SafeInline, and a command has the line under its row to
// itself.
func NoteGitChanges(indent string, changes []forkspace.GitChange) {
	if len(changes) == 0 {
		return
	}
	ui.Note("%s%s", indent, forkspace.GitChangesHeading)
	for _, change := range changes {
		ui.Note("%s  %s", indent, change.Row(ui.SafeInline))
		if change.Fix != "" {
			ui.Note("%s    %s", indent, ui.SafeInline(change.Fix))
		}
	}
}
