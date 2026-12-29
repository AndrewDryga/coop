package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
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

const lfsUsage = "coop lfs [--json | release <file|sha256> | release <sha256> --digest <digest> --yes]"

// lfsJSON is coop lfs --json: each Git LFS payload that boxes do not get, with its files in HEAD.
type lfsJSON struct {
	Version  int           `json:"version"`
	Withheld []lfsFileJSON `json:"withheld"`
	// Waiting is why boxes get every Git LFS file of the project as a pointer for now.
	Waiting string `json:"waiting,omitempty"`
}

type lfsFileJSON struct {
	forkspace.WithheldLFSFile
	PathsDisplay []string `json:"paths_display"` // hidden characters escaped
	// Digest names what a program showed the person: the project, the hash and its files. The answer
	// takes it back.
	Digest string `json:"digest"`
}

func lfsDigest(repo string, file forkspace.WithheldLFSFile) string {
	sum := sha256.New()
	for _, part := range append([]string{repo, file.SHA256}, file.Paths...) {
		// With its length, since JSON would write two paths that are not UTF-8 the same way.
		fmt.Fprintf(sum, "%d:%s", len(part), part)
	}
	return fmt.Sprintf("%x", sum.Sum(nil))
}

// cmdLFS lists the Git LFS files whose contents boxes do not get, or lets a person give them one.
func (a *app) cmdLFS(args []string) (int, error) {
	asJSON, release, digest := false, "", ""
	switch {
	case len(args) == 0:
	case args[0] == "release":
		var code int
		var err error
		if release, digest, code, err = lfsReleaseArgs(args[1:]); err != nil {
			return code, err
		}
		if inBox() {
			return 1, errors.New("only a person on this computer can release a Git LFS file, never a box")
		}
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
	if digest != "" {
		return releaseShownLFS(ctx, repo, files, release, digest)
	}
	if release != "" {
		var confirm func(string) bool // nil: nobody is there to answer
		if ui.IsTerminal(os.Stdin) && ui.IsTerminal(os.Stderr) {
			confirm = func(prompt string) bool { return ui.Confirm(prompt, false) }
		}
		return releaseLFS(ctx, repo, files, release, confirm)
	}
	return 0, printLFS(os.Stdout, repo, files, waits, asJSON)
}

// inBox is whether a box or a controller's job runs this coop. Boxes have no coop of their own.
func inBox() bool {
	return os.Getenv("COOP_BOX") != "" || os.Getenv(box.ControllerJobEnv) != ""
}

// lfsReleaseArgs reads what follows coop lfs release. --digest and --yes go together, as for coop approve.
func lfsReleaseArgs(args []string) (target, digest string, code int, err error) {
	const command = "coop lfs release"
	yes := false
	for i := 0; i < len(args); {
		value, consumed, ok, err := ui.FlagValue(args, i, "--digest")
		switch {
		case err != nil:
			return "", "", 2, ui.MissingOptionValue("--digest", command, command+" <sha256> --digest <digest> --yes")
		case ok && digest != "":
			return "", "", 2, ui.RepeatedOption("--digest", command)
		case ok:
			digest = value
			i += consumed
			continue
		case args[i] == "--yes" && yes:
			return "", "", 2, ui.RepeatedOption("--yes", command)
		case args[i] == "--yes":
			yes = true
		case strings.HasPrefix(args[i], "-"):
			return "", "", 2, ui.UnknownOptionAmong(args[i], command, []string{"--digest", "--yes"})
		case target != "":
			return "", "", 2, ui.UnexpectedArgument(args[i], command, lfsUsage)
		default:
			target = args[i]
		}
		i++
	}
	switch {
	case target == "":
		return "", "", 2, ui.MissingArgument("<file|sha256>", command, lfsUsage)
	case yes && digest == "":
		return "", "", 2, ui.OptionNeedsAnother("--yes", "--digest", command)
	case digest != "" && !yes:
		return "", "", 2, ui.OptionNeedsAnother("--digest", "--yes", command)
	}
	return target, digest, 0, nil
}

func printLFS(w io.Writer, repo string, files []forkspace.WithheldLFSFile, waits string, asJSON bool) error {
	if asJSON {
		doc := lfsJSON{Version: 1, Withheld: []lfsFileJSON{}, Waiting: waits}
		for _, file := range files {
			doc.Withheld = append(doc.Withheld, lfsFileJSON{WithheldLFSFile: file, PathsDisplay: lfsPathsShown(file), Digest: lfsDigest(repo, file)})
		}
		body, err := json.MarshalIndent(doc, "", "  ")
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
	return strings.Join(lfsPathsShown(file), ", ")
}

func lfsPathsShown(file forkspace.WithheldLFSFile) []string {
	names := make([]string, len(file.Paths))
	for i, path := range file.Paths {
		names[i] = ui.SafeInline(path)
	}
	return names
}

// releaseLFS gives boxes the contents behind target, a file of HEAD or a hash. An agent named the hash
// without having the contents, so only a person can say that the project may share them.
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
	name := lfsName(files[at])
	if !confirm("Give boxes the contents of " + name + "?") {
		ui.Note("Nothing changed.")
		return 1, nil
	}
	return saveLFSRelease(ctx, repo, files[at])
}

// releaseShownLFS is the answer of a program that showed the person one entry of coop lfs --json. It takes
// only a hash, and refuses once the entry is not what the person saw.
func releaseShownLFS(ctx context.Context, repo string, files []forkspace.WithheldLFSFile, hash, digest string) (int, error) {
	at := slices.IndexFunc(files, func(file forkspace.WithheldLFSFile) bool { return file.SHA256 == hash })
	if at < 0 {
		return 1, ui.UnknownValue("Git LFS hash", hash, "coop lfs release", "It is not on the list of coop lfs.", "")
	}
	if lfsDigest(repo, files[at]) != digest {
		return 1, ui.CommandFailed("The Git LFS file changed after you reviewed it, so nothing was released", "",
			[2]string{"Review:", "coop lfs --json"})
	}
	return saveLFSRelease(ctx, repo, files[at])
}

func saveLFSRelease(ctx context.Context, repo string, file forkspace.WithheldLFSFile) (int, error) {
	if err := forkspace.ReleaseWithheldLFS(ctx, repo, file.SHA256); err != nil {
		return 1, err
	}
	// Listed again: a person can take a while to answer, and the release is saved whatever this says.
	_, waits, err := forkspace.WithheldLFSList(ctx, repo)
	if err != nil {
		waits = err.Error()
	}
	if waits != "" {
		ui.OK("Released %s.", lfsName(file))
		ui.Warn("%s", waits)
		return 0, nil
	}
	ui.OK("New boxes get the contents of %s.", lfsName(file))
	return 0, nil
}

func lfsName(file forkspace.WithheldLFSFile) string {
	name := "sha256 " + file.SHA256
	if len(file.Paths) > 0 {
		name = lfsPaths(file) + " (" + name + ")"
	}
	return name
}
