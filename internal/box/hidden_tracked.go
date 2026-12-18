package box

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/ui"
)

// hiddenPaths is the paths under root this admission hides, relative to root with forward slashes.
func (a *filesystemAdmission) hiddenPaths(root string) []string {
	var hidden []string
	for _, snapshot := range a.snapshots {
		if snapshot.root != root {
			continue
		}
		for _, entry := range snapshot.policy.Entries {
			if entry.Flags&fsfilter.Secret != 0 {
				hidden = append(hidden, entry.Path)
			}
		}
	}
	return hidden
}

// mountHiddenPaths is the paths a mount plan hides under workdir, relative to it.
func mountHiddenPaths(mounts []Mount, workdir string) []string {
	var hidden []string
	for _, m := range mounts {
		if m.Kind != Decoy && m.Kind != DirDecoy {
			continue
		}
		if rel, inside := strings.CutPrefix(m.Target, workdir+"/"); inside {
			hidden = append(hidden, rel)
		}
	}
	return hidden
}

// trackedHiddenPaths is the hidden paths that Git tracks in repo, sorted: a hidden file in the index,
// or a hidden folder with an indexed file inside it. A hidden path under another hidden path is left
// to its parent. It reads the index on the host, where the files are readable, and changes nothing:
// "git ls-files" neither refreshes the index nor writes it. A folder that is not a repository root
// has no Git in its box, so it lists nothing.
func trackedHiddenPaths(repo string, hidden []string) ([]string, error) {
	if len(hidden) == 0 {
		return nil, nil
	}
	if _, err := os.Lstat(filepath.Join(repo, ".git")); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	// The whole index in one call: a pathspec per hidden path would pass repository file names as Git
	// arguments, and a project can hide more paths than one command line holds.
	out, err := forkspace.GitOutput(repo, "ls-files", "-z")
	if err != nil {
		return nil, err
	}
	hides := make(map[string]bool, len(hidden))
	for _, name := range hidden {
		hides[name] = true
	}
	found := map[string]bool{}
	for _, file := range strings.Split(out, "\x00") {
		if file == "" {
			continue
		}
		// The outermost hidden path that holds file, if any.
		for end := 0; end < len(file); {
			next := strings.IndexByte(file[end:], '/')
			if next < 0 {
				end = len(file)
			} else {
				end += next
			}
			if hides[file[:end]] {
				found[file[:end]] = true
				break
			}
			end++
		}
	}
	tracked := make([]string, 0, len(found))
	for name := range found {
		tracked = append(tracked, name)
	}
	slices.Sort(tracked)
	return tracked, nil
}

// TracksHiddenPath reports whether Git in repo tracks a path that a box launched there hides
// (NewShadowDecider), in its index or, when onto is not "", in that commit's tree: Git in such a box
// sees the path as modified, so "git rebase" refuses to start there. A path the decider cannot judge,
// such as one under an unreadable .coopignore, counts as hidden. It reads on the host and writes
// nothing.
func TracksHiddenPath(repo, onto string) (bool, error) {
	listings := [][]string{{"ls-files", "-z"}}
	if onto != "" {
		listings = append(listings, []string{"ls-tree", "-r", "-z", "--name-only", onto})
	}
	hidden := NewShadowDecider(repo)
	judged := map[string]bool{}
	hides := func(rel string) bool {
		if verdict, ok := judged[rel]; ok {
			return verdict
		}
		verdict, err := hidden(rel)
		judged[rel] = verdict || err != nil
		return judged[rel]
	}
	for _, args := range listings {
		out, err := forkspace.GitOutput(repo, args...)
		if err != nil {
			return false, err
		}
		for _, file := range strings.Split(out, "\x00") {
			// The file itself and every folder above it: a hidden folder hides what it holds.
			for end := 0; file != "" && end < len(file); end++ {
				next := strings.IndexByte(file[end:], '/')
				if next < 0 {
					end = len(file)
				} else {
					end += next
				}
				if hides(file[:end]) {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

// HiddenTrackedEnv names the tracked paths a box hides to the programs in it, one on a line.
// coop-delegate reads it to leave exactly those paths out of its Git status checks.
const HiddenTrackedEnv = "COOP_HIDDEN_TRACKED"

// hiddenTrackedEnv is the box's COOP_HIDDEN_TRACKED setting, or "" when there is nothing to name.
// A list Git could not give, or a path with a line break in it, sets nothing: the reader then
// sees the hidden files as changes and stops, as it did before the list existed.
func hiddenTrackedEnv(tracked []string, listErr error) string {
	if listErr != nil || len(tracked) == 0 {
		return ""
	}
	for _, name := range tracked {
		if name == "" || strings.ContainsAny(name, "\n\r\x00") {
			return ""
		}
	}
	return HiddenTrackedEnv + "=" + strings.Join(tracked, "\n")
}

const (
	// maxHiddenTrackedNamed bounds the note: each named path appears once in the list and once in
	// every command.
	maxHiddenTrackedNamed = 20
	// maxHiddenTrackedPathBytes keeps one long file name from filling the agent's instructions.
	maxHiddenTrackedPathBytes = 200
)

// hiddenTrackedNoteHeading starts the note in every form it takes.
const hiddenTrackedNoteHeading = "\n# Hidden tracked files (coop secret protection)\n"

// hiddenTrackedGitRule is the part of the note that holds for any Git check: an agent that read
// exit 128 as "no changes" reported a tree clean that it had not checked.
const hiddenTrackedGitRule = "\"git diff --quiet\" and \"git diff --exit-code\" exit 0 for no difference and 1 for a difference.\n" +
	"Any other exit status is a failed check: it shows neither a clean tree nor a change.\n"

// hiddenTrackedNote tells the agents in a box which tracked paths the box hides and which Git checks
// stay valid beside them. The box has no other way to learn the list (docs/secrets.md), and without it
// an agent cannot tell a hidden path from its own edit: under eBPF protection Git cannot read a
// tracked hidden file, so "git status" shows it as modified and "git diff --quiet HEAD" stops with
// "cannot hash" and exit 128; under mount protection the file reads as empty. listErr is why the
// tracked paths could not be listed; the note then says the list is missing rather than say nothing.
//
// A name that cannot be written safely on one line, or is too long, is counted and not named, and
// so are the names past maxHiddenTrackedNamed. The commands cannot leave those out, and the note
// says so.
func hiddenTrackedNote(tracked []string, mountProtected bool, listErr error) string {
	if listErr != nil {
		return hiddenTrackedNoteHeading +
			"co:op could not list the tracked paths that this box hides, so none are named here.\n" +
			"A hidden tracked path shows as modified in \"git status\", and a Git command that reads it can stop\n" +
			"with \"Permission denied\" and \"cannot hash\", exit 128. That is not an edit of yours.\n" +
			hiddenTrackedGitRule
	}
	if len(tracked) == 0 {
		return ""
	}
	var named []string
	for _, name := range tracked {
		if len(named) < maxHiddenTrackedNamed && len(name) <= maxHiddenTrackedPathBytes && shellPlain(name) {
			named = append(named, name)
		}
	}
	unnamed := len(tracked) - len(named)

	var b strings.Builder
	b.WriteString(hiddenTrackedNoteHeading)
	b.WriteString("Git tracks these paths and this box hides them:\n")
	for _, name := range named {
		b.WriteString("  " + name + "\n")
	}
	if unnamed > 0 {
		fmt.Fprintf(&b, "  and %d more, not named here\n", unnamed)
	}
	if mountProtected {
		b.WriteString("Each one is an empty read-only file or folder in this box, so \"git status\" and \"git diff\" show it\n" +
			"as modified or deleted. That is not an edit of yours.\n")
	} else {
		b.WriteString("\"git status\" shows each one as modified, and a Git command that reads one stops with\n" +
			"\"Permission denied\" and \"cannot hash\", exit 128. Neither is an edit of yours.\n")
	}
	b.WriteString(hiddenTrackedGitRule)
	if len(named) > 0 {
		var excludes strings.Builder
		for _, name := range named {
			excludes.WriteString(" " + shellQuote(":(top,exclude,literal)"+name))
		}
		b.WriteString("These commands leave the named paths out, from any folder of the repository:\n")
		for _, command := range []string{"git status --short", "git diff --quiet", "git diff --quiet HEAD"} {
			b.WriteString("  " + command + " -- ':(top)'" + excludes.String() + "\n")
		}
		b.WriteString("Their result covers every path but those, and says nothing about those.\n")
	}
	if unnamed > 0 {
		b.WriteString("No command here leaves out the paths that are not named: a check can still fail on one of them or\n" +
			"show it as changed.\n")
	}
	b.WriteString("\"git diff --cached --quiet\" compares the index with HEAD and reads no file, so it works for every\n" +
		"path, hidden ones included.\n" +
		"\"git rebase\" refuses to start while a hidden path shows as modified (\"You have unstaged changes\").\n" +
		"Do not work around that: say in your report that the rebase needs a host session.\n" +
		"In your report, list the hidden paths as not checked in this box.\n")
	return b.String()
}

// shellPlain reports whether name can stand on a line of the note and inside single quotes of a
// shell command exactly as it is: no control, invisible or direction-changing character, and
// valid UTF-8.
func shellPlain(name string) bool {
	return name != "" && ui.SafeInline(name) == name
}

// shellQuote writes value as one single-quoted POSIX shell word.
func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
