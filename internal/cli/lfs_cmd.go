package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

// lfsCommands is the coop lfs family's verbs; plain `coop lfs` lists.
var lfsCommands = []string{"release"}

const lfsUsage = "coop lfs [--json | release <file|sha256>]"

// lfsJSON is coop lfs --json: each Git LFS payload that boxes do not get, with its files in HEAD.
type lfsJSON struct {
	Version  int                         `json:"version"`
	Withheld []forkspace.WithheldLFSFile `json:"withheld"`
	// Waiting is why boxes get every Git LFS file of the project as a pointer for now.
	Waiting string `json:"waiting,omitempty"`
}

// cmdLFS lists the Git LFS files whose contents boxes do not get, or lets a person give them one.
func (a *app) cmdLFS(args []string) (int, error) {
	asJSON, release := false, ""
	switch {
	case len(args) == 0:
	case args[0] == "release":
		if len(args) < 2 {
			return 2, ui.MissingArgument("<file|sha256>", "coop lfs release", lfsUsage)
		}
		if len(args) > 2 {
			return 2, ui.UnexpectedArgument(args[2], "coop lfs release", lfsUsage)
		}
		if strings.HasPrefix(args[1], "-") {
			return 2, unknownOptionErr(args[1], "coop lfs release", nil)
		}
		release = args[1]
	case args[0] == "--json" && len(args) == 1:
		asJSON = true
	default:
		return 2, extraArgErr(args[len(args)-1], "coop lfs", lfsUsage, []string{"--json"})
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return 1, err
	}
	ctx := context.Background()
	files, waits, err := forkspace.WithheldLFSList(ctx, repo)
	if err != nil {
		return 1, err
	}
	if release != "" {
		var confirm func(string) bool // nil: nobody is there to answer
		if ui.IsTerminal(os.Stdin) && ui.IsTerminal(os.Stderr) {
			confirm = func(prompt string) bool { return ui.Confirm(prompt, false) }
		}
		return releaseLFS(ctx, repo, files, release, confirm)
	}
	return 0, printLFS(os.Stdout, files, waits, asJSON)
}

func printLFS(w io.Writer, files []forkspace.WithheldLFSFile, waits string, asJSON bool) error {
	if asJSON {
		body, err := json.MarshalIndent(lfsJSON{Version: 1, Withheld: append([]forkspace.WithheldLFSFile{}, files...), Waiting: waits}, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(w, string(body))
		return err
	}
	if waits != "" {
		ui.Warn("%s", waits)
		if len(files) == 0 {
			return nil
		}
	}
	if len(files) == 0 {
		ui.Note("Boxes get every Git LFS file of this project.")
		return nil
	}
	if _, err := fmt.Fprintln(w, "Git LFS files that boxes get as pointers:"); err != nil {
		return err
	}
	for _, file := range files {
		if _, err := fmt.Fprintf(w, "  %s  %s\n", file.SHA256, lfsPaths(file)); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintln(w, "\nGive one to boxes: coop lfs release <file|sha256>")
	return err
}

func lfsPaths(file forkspace.WithheldLFSFile) string {
	if len(file.Paths) == 0 {
		return "(not in the current commit)"
	}
	names := make([]string, len(file.Paths))
	for i, path := range file.Paths {
		names[i] = ui.SafeInline(path)
	}
	return strings.Join(names, ", ")
}

// releaseLFS gives boxes the contents behind target, a file of HEAD or a hash. An agent named the hash
// without having the contents, so only a person at a terminal can say that the project may share them.
func releaseLFS(ctx context.Context, repo string, files []forkspace.WithheldLFSFile, target string, confirm func(string) bool) (int, error) {
	at := slices.IndexFunc(files, func(file forkspace.WithheldLFSFile) bool {
		return file.SHA256 == target || slices.Contains(file.Paths, target)
	})
	if at < 0 {
		return 1, ui.UnknownValue("Git LFS file", target, "coop lfs release", "It is not on the list of coop lfs.", "")
	}
	if confirm == nil {
		return 1, netTerminalOnly("coop lfs release")
	}
	file := files[at]
	name := "sha256 " + file.SHA256
	if len(file.Paths) > 0 {
		name = lfsPaths(file) + " (" + name + ")"
	}
	if !confirm("Give boxes the contents of " + name + "?") {
		ui.Note("Nothing changed.")
		return 1, nil
	}
	if err := forkspace.ReleaseWithheldLFS(ctx, repo, file.SHA256); err != nil {
		return 1, err
	}
	ui.OK("New boxes get the contents of %s.", name)
	return 0, nil
}
