package cli

import (
	"encoding/json"
	"errors"
	"os"

	"github.com/AndrewDryga/coop/internal/box"
)

// desktopApprovalFile is the changed text of one file of a settings or plugins review.
type desktopApprovalFile struct {
	Change    string                `json:"change"`
	Path      string                `json:"path"`
	Operation string                `json:"operation"`
	Diff      []box.HostFileDiffRow `json:"diff"`
}

// cmdDesktopApprovalFiles prints the changed lines of an agent's own settings or plugins, for the
// review the app has open. Their text is no part of coop approve --json, which others read too.
func (a *app) cmdDesktopApprovalFiles(args []string) (int, error) {
	if len(args) != 1 || args[0] == "" {
		return 1, errors.New("expected the digest of the review")
	}
	repo, err := netApprovalProject(a.cfg.RepoOverride)
	if err != nil {
		return 1, err
	}
	files, err := box.ReadApprovalFileText(a.cfg, repo, args[0])
	if err != nil {
		return 1, err
	}
	out := make([]desktopApprovalFile, 0, len(files))
	for _, file := range files {
		entry := desktopApprovalFile{Change: file.Change, Path: hostFileLineShown(file.Path), Operation: file.Operation}
		for _, row := range file.Diff {
			entry.Diff = append(entry.Diff, box.HostFileDiffRow{Kind: row.Kind, Text: hostFileLineShown(row.Text)})
		}
		out = append(out, entry)
	}
	return 0, json.NewEncoder(os.Stdout).Encode(map[string]any{"files": out})
}
