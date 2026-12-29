package forkspace

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/AndrewDryga/coop/internal/safefile"
)

// A fork's commits can reach the project without a land: the person pushes the fork, merges the pull request
// and pulls. A squash gives the pointers new commits, so nothing in the pulled history tells them from the
// project's own. co:op therefore reads the pointers of a fork while the fork is there: before the project
// gives payloads to a box, before a rebase and before the fork is removed.

// forkPointersSuffix ends the name of the record of what co:op has read in fork <name>.
const forkPointersSuffix = ".pointers.json"

// forkPointersLimit bounds the record: forkStartsKept commits and forkSeenKept more fit in it.
const forkPointersLimit = 512 << 10

const (
	forkStartsKept = 2000
	forkSeenKept   = 500
)

type forkPointers struct {
	// Start is the project's commits that the fork's clone came with, its own first. No box had written to it.
	Start []string `json:"start,omitempty"`
	// Untrusted says that co:op read Start later, in a fork that has no such record. It proves nothing then.
	Untrusted bool `json:"untrusted,omitempty"`
	// Seen is commits whose pointers need no other look: the fork's own at earlier looks, and the project's
	// that a rebase puts it on.
	Seen []string `json:"seen,omitempty"`
	// Tips is a digest of the fork's branches at the last look. While they stay, there is nothing to read.
	Tips string `json:"tips,omitempty"`
}

func readForkPointers(repo, name string) (record forkPointers, found bool, err error) {
	path := filepath.Join(StateDir(repo), name+forkPointersSuffix)
	data, err := ReadRecord(path, "record of a fork's Git LFS pointers", forkPointersLimit)
	if errors.Is(err, os.ErrNotExist) {
		return record, false, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &record)
	}
	if err == nil && slices.ContainsFunc(slices.Concat(record.Start, record.Seen), func(commit string) bool { return !ValidObjectID(commit) }) {
		err = errors.New("invalid commit")
	}
	if err != nil {
		return forkPointers{}, false, fmt.Errorf("%s: %w", path, err)
	}
	return record, true, nil
}

// startForkPointers records the commits in the new clone at ws, before the first box can write there.
func startForkPointers(ctx context.Context, repo, name, ws string) error {
	start, err := cloneStart(ctx, ws, "")
	if err != nil {
		return err
	}
	if head, err := gitOutputContext(ctx, ws, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err == nil {
		start = distinct(append([]string{head}, start...))
	}
	return writeMergeRecord(repo, name+forkPointersSuffix, forkPointers{Start: start})
}

// cloneStart is the last commits of the project's branches in a clone, without the branch except.
func cloneStart(ctx context.Context, ws, except string) ([]string, error) {
	branches, err := gitOutputContext(ctx, ws, "for-each-ref", "--format=%(objectname) %(refname)", "--sort=-committerdate",
		fmt.Sprintf("--count=%d", forkStartsKept), "refs/remotes/origin")
	if err != nil {
		return nil, err
	}
	var start []string
	for line := range strings.Lines(branches) {
		commit, name, _ := strings.Cut(strings.TrimSpace(line), " ")
		// co:op's own review branches hold a fork's commits, which prove nothing.
		if strings.HasPrefix(name, "refs/remotes/origin/review/") || except != "" && name == "refs/remotes/origin/"+except {
			continue
		}
		start = append(start, commit)
	}
	return distinct(start), nil
}

func distinct(commits []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, commit := range commits {
		if !seen[commit] {
			seen[commit] = true
			out = append(out, commit)
		}
	}
	return out
}

// unreadFork is a fork whose pointers co:op cannot read. It can have named any payload of the project, so none
// goes to a box meanwhile. A box can break its own fork, so nothing else may stop for it.
type unreadFork struct {
	folder, name string
	err          error
}

func (f unreadFork) Error() string {
	return fmt.Sprintf("co:op cannot read which Git LFS files fork %s names (%s). Until it can, boxes get the project's Git LFS files as pointers. "+
		"coop fork rm %s ends this, and boxes can then get files that only its unread commits name", f.name, gitErrorText(f.err), f.name)
}

func (f unreadFork) Unwrap() error { return f.err }

// unreadForks is every one of a project, or none.
type unreadForks []unreadFork

// reason is nil for none.
func (f unreadForks) reason() error {
	if len(f) == 0 {
		return nil
	}
	if len(f) == 1 {
		return f[0]
	}
	return fmt.Errorf("%w (and %d more forks that co:op cannot read)", f[0], len(f)-1)
}

// gitErrorText is err on one line, with what Git printed. A box can choose some of that.
func gitErrorText(err error) string {
	text := err.Error()
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) > 0 {
		text += ": " + string(exit.Stderr)
	}
	text = strings.Join(strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsGraphic(r) || unicode.IsSpace(r) }), " ")
	if runes := []rune(text); len(runes) > 400 {
		text = string(runes[:400]) + "…"
	}
	return text
}

// recordForkPointers puts on record what the forks of the project at repository name without having it. It
// covers the forks of every worktree of the project, since they share one Git LFS store. unread is the forks
// that it could not read.
func recordForkPointers(ctx context.Context, repository string) (unreadable unreadForks, err error) {
	var forks [][2]string
	var unread error
	for _, folder := range projectFolders(repository) {
		names, err := Names(folder)
		unread = errors.Join(unread, err)
		for _, name := range names {
			forks = append(forks, [2]string{folder, name})
		}
	}
	if len(forks) == 0 && unread == nil || !mayHoldLFS(repository) {
		return nil, nil
	}
	if unread != nil {
		return nil, unread
	}
	for _, fork := range forks {
		err := readForkCommits(ctx, repository, fork[0], fork[1], "")
		var broken unreadFork
		if errors.As(err, &broken) {
			unreadable = append(unreadable, broken)
		} else if err != nil {
			return nil, err
		}
	}
	return unreadable, nil
}

// provenBefore is the only history of the project that can prove a payload while some forks are unread, for
// listAbsentLFS: what the project had before each of them. A later commit can be such a fork's, pulled.
func provenBefore(ctx context.Context, repository string, unread unreadForks) ([][]string, error) {
	if len(unread) == 0 {
		return nil, nil
	}
	nothing := [][]string{nil, nil}
	var starts []string
	for _, fork := range unread {
		record, found, err := readForkPointers(fork.folder, fork.name)
		if err != nil || !found || record.Untrusted || len(record.Start) == 0 {
			return nothing, ctx.Err()
		}
		starts = append(starts, record.Start[0])
	}
	starts = distinct(starts)
	if there, err := existingCommits(ctx, repository, starts); err != nil || len(there) != len(starts) {
		return nothing, err
	}
	base, err := gitOutputContext(ctx, repository, append([]string{"merge-base", "--octopus"}, starts...)...)
	if err != nil || !ValidObjectID(base) {
		return nothing, ctx.Err()
	}
	return [][]string{{base}, nil}, nil
}

// RecordForkPointers does it for one fork before its commits can go: a rebase, a land or a removal. onto is the
// project's commit that a rebase puts the fork on, or "".
func RecordForkPointers(ctx context.Context, repo, name, onto string) error {
	if !mayHoldLFS(repo) {
		return nil
	}
	return readForkCommits(ctx, repo, repo, name, onto)
}

// mayHoldLFS reports whether the project has a payload to give. Most have none, and then no fork is read.
func mayHoldLFS(repository string) bool {
	_, common, err := gitDirsOf(repository)
	return err == nil && slices.ContainsFunc(givenLFSFolders(common), holdsLFSObjects)
}

func holdsLFSObjects(folder string) bool {
	objects, err := os.Open(filepath.Join(folder, "objects"))
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	defer objects.Close()
	names, err := objects.Readdirnames(1)
	return len(names) > 0 || !errors.Is(err, io.EOF)
}

// projectFolders is the checkouts whose forks can bring commits to repository: its own folder, the main
// worktree and the linked ones. A registration that cannot be read has no folder to look in.
func projectFolders(repository string) []string {
	folders := []string{repository}
	_, common, err := gitDirsOf(repository)
	if err != nil {
		return folders
	}
	if filepath.Base(common) == ".git" {
		folders = append(folders, filepath.Dir(common))
	}
	if store, err := safefile.OpenRoot(common); err == nil {
		defer store.Close()
		if trees, err := safefile.OpenDir(store, "worktrees"); err == nil {
			defer trees.Close()
			names, _ := trees.Readdirnames(-1)
			for _, name := range names {
				back, err := safefile.ReadRegular(trees, filepath.Join(name, "gitdir"), 4096)
				if tree := filepath.Dir(strings.TrimSuffix(string(back), "\n")); err == nil && filepath.IsAbs(tree) {
					folders = append(folders, tree)
				}
			}
		}
	}
	var out []string
	var homes []os.FileInfo
	for _, folder := range folders {
		// One folder can have two spellings, and its forks need one look.
		home, err := os.Stat(Home(folder))
		if err != nil || slices.ContainsFunc(homes, func(seen os.FileInfo) bool { return os.SameFile(seen, home) }) {
			continue
		}
		homes, out = append(homes, home), append(out, folder)
	}
	return out
}

// readForkCommits puts on record the pointers in fork name's new commits whose payloads the fork does not
// have. Only the project's commits from before the fork's first box can prove that such a payload is the
// project's own file (listAbsentLFS): a newer one may be the fork's, pulled or squashed. The error is an
// unreadFork for everything that a box can cause.
func readForkCommits(ctx context.Context, repository, folder, name, onto string) error {
	ws := Workspace(folder, name)
	unread := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, ErrWithheldLFSUnreadable) {
			return err
		}
		return unreadFork{folder, name, err}
	}
	if !holdsRepository(ws) {
		return ctx.Err()
	}
	tips, look, err := forkTips(ctx, ws)
	if err != nil {
		return unread(err)
	}
	if len(tips) == 0 {
		return nil // no commit
	}
	record, found, err := readForkPointers(folder, name)
	if err != nil {
		return unread(err)
	}
	if found && record.Tips == look && (onto == "" || slices.Contains(record.Seen, onto)) {
		return nil
	}
	if !found {
		// A fork from before this record. Its box could have moved these branches, but nothing else says
		// where the project's commits end.
		if record.Start, err = cloneStart(ctx, ws, name); err != nil {
			return unread(err)
		}
		record.Untrusted = true
	}
	bases, err := readForkBases(folder, name)
	if err != nil {
		bases = nil // an unreadable record proves nothing
	}
	var known []string
	if !record.Untrusted {
		known = record.Start
	}
	if err := listForkPointers(ctx, repository, ws, tips, slices.Concat(record.Start, bases, record.Seen), known, bases); err != nil {
		return unread(err)
	}
	unlock, err := LockStateContext(ctx, folder, withheldLFSLock)
	if err != nil {
		return err
	}
	defer unlock()
	// Another look, or the start of a rebase, can have written meanwhile.
	if now, again, err := readForkPointers(folder, name); err != nil {
		return err
	} else if again {
		record.Seen = append(record.Seen, now.Seen...)
	}
	if ValidObjectID(onto) {
		record.Seen = append([]string{onto}, record.Seen...)
	}
	record.Tips = look
	record.Seen = distinct(append(slices.Clone(tips), record.Seen...))
	record.Seen = record.Seen[:min(len(record.Seen), forkSeenKept)]
	return writeMergeRecord(folder, name+forkPointersSuffix, record)
}

// holdsRepository reports whether a person could run Git in the folder: it has a .git of any kind, or is a
// bare repository itself.
func holdsRepository(ws string) bool {
	for _, name := range []string{".git", "HEAD"} {
		if _, err := os.Lstat(filepath.Join(ws, name)); !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

// forkTips is the commits of the fork's branches and its checkout, and a digest of them. A repository without
// a commit has none.
func forkTips(ctx context.Context, ws string) (tips []string, digest string, err error) {
	out, err := gitOutputContext(ctx, ws, "show-ref", "--head", "--heads")
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && len(exit.Stderr) == 0 {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	for line := range strings.Lines(out) {
		if commit, _, _ := strings.Cut(line, " "); ValidObjectID(commit) {
			tips = append(tips, commit)
		}
	}
	slices.Sort(tips)
	tips = slices.Compact(tips)
	return tips, fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(tips, " ")))), nil
}

// listForkPointers reads the pointers that the commits of tips add to those of seen. known and bases are the
// project's commits that the fork started from and was put on.
func listForkPointers(ctx context.Context, repository, ws string, tips, seen, known, bases []string) error {
	var revisions strings.Builder
	for _, commit := range tips {
		revisions.WriteString(commit + "\n")
	}
	for _, commit := range distinct(seen) {
		revisions.WriteString("^" + commit + "\n")
	}
	ctx, cancel := context.WithTimeout(ctx, PayloadTimeLimit)
	defer cancel()
	stores, err := openForkLFSStores(ws)
	if err != nil {
		stores = nil // a box can break its own, and then shows no payload
	}
	defer closeLFSStores(stores)
	absent := map[string]int64{}
	if err := visitAddedLFSBlobs(ctx, ws, revisions.String(), []string{"--ignore-missing", "--stdin"},
		func(_ string, data []byte) error {
			for oid, size := range lfsPayloads(data) {
				if oid == emptyLFSPayload {
					continue
				}
				if _, held := lfsStoreWith(ctx, stores, LFSPointer{OID: oid, Size: size}); size < 0 || !held {
					absent[oid] = size
				}
			}
			return ctx.Err()
		}); err != nil || len(absent) == 0 {
		return err
	}
	fork := map[string]bool{}
	log, err := GitCommand(ctx, ws, "log", "-z", "--format=%H", "--ignore-missing", "--stdin", "--")
	if err != nil {
		return err
	}
	log.Stdin = strings.NewReader(revisions.String())
	if err := VisitGitRecords(log, func(commit string) error { fork[commit] = true; return nil }); err != nil {
		return errors.Join(err, ctx.Err())
	}
	own := slices.Clone(bases)
	if len(known) > 0 {
		own = append(own, known[0])
	}
	// The project's history can have been rewritten since.
	if own, err = existingCommits(ctx, repository, own); err != nil {
		return err
	}
	if known, err = existingCommits(ctx, repository, known); err != nil {
		return err
	}
	return changeLFSRecord(ctx, repository, func(record lfsRecord) error {
		for _, commit := range own {
			if err := visitLFSBlobs(ctx, repository, commit, nil, func(pointer LFSPointer) error {
				for oid := range lfsPayloads(pointer.data) {
					if _, listed := record.withheld[oid]; !listed {
						delete(absent, oid) // the project's file, and the fork started with it
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}
		for oid := range absent {
			if _, listed := record.withheld[oid]; !listed {
				record.unlanded[oid] = true
			}
		}
		return listAbsentLFS(ctx, repository, record.withheld, nil, absent, fork, [][]string{own, known})
	})
}

// existingCommits is the commits that the repository has, each once.
func existingCommits(ctx context.Context, repository string, commits []string) ([]string, error) {
	check, cleanup, err := observationGitCommand(ctx, repository, "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	defer cleanup()
	check.Stdin = strings.NewReader(strings.Join(distinct(commits), "\n") + "\n")
	out, err := check.Output()
	if err != nil {
		return nil, errors.Join(err, ctx.Err())
	}
	var found []string
	for line := range strings.Lines(string(out)) {
		if commit, ok := strings.CutSuffix(strings.TrimSpace(line), " commit"); ok {
			found = append(found, commit)
		}
	}
	return found, nil
}
