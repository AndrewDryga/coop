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
	"sync"
	"time"
	"unicode"

	"github.com/AndrewDryga/coop/internal/safefile"
)

// A fork's commits can reach the project without a land: the person pushes the fork, merges the pull request
// and pulls. A squash gives the pointers new commits, so nothing in the pulled history tells them from the
// project's own. co:op therefore reads the pointers of a fork while the fork is there: before the project
// gives payloads to a box, before a rebase and before the fork is removed.

// forkPointersSuffix ends the name of the record of what co:op has read in fork <name>.
const forkPointersSuffix = ".pointers.json"

// forkPointersLimit bounds the record. All that the constants below keep fits in it.
const forkPointersLimit = 512 << 10

const (
	forkStartsKept = 2000
	forkCloneKept  = 2000
	forkSeenKept   = 500
	forkFetched    = 500
)

type forkPointers struct {
	// Start is the project's commits that the fork's clone came with, its own first. No box had written to it.
	Start []string `json:"start,omitempty"`
	// Untrusted says that co:op read Start later, in a fork that has no such record. It proves nothing then.
	Untrusted bool `json:"untrusted,omitempty"`
	// Clone is what else the clone came with: tags, and co:op's review branches. The fork did not write them, so
	// their pointers need no look, but they prove nothing: a review branch holds another fork's commits.
	Clone []string `json:"clone"`
	// Fetched is the project's commits that the fork got later. A local branch of the project had each when co:op
	// first saw it here, so they prove what the project's history does, for the looks after that one.
	Fetched []string `json:"fetched,omitempty"`
	// Seen is commits whose pointers need no other look: the fork's own at earlier looks, and the project's
	// that a rebase puts it on.
	Seen []string `json:"seen,omitempty"`
	// Tips is a digest of forkTips at the last look. While they stay, there is nothing to read.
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
	if err == nil && slices.ContainsFunc(slices.Concat(record.Start, record.Clone, record.Fetched, record.Seen), func(commit string) bool { return !ValidObjectID(commit) }) {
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
	others := []string{"for-each-ref", "--format=%(objectname)", "--sort=-creatordate"}
	if head, err := gitOutputContext(ctx, ws, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err == nil {
		start = distinct(append([]string{head}, start...))
		others = append(others, "--no-merged="+head)
	}
	refs, err := gitOutputContext(ctx, ws, others...)
	if err != nil {
		return err
	}
	clone := newTo(start, strings.Fields(refs))
	return writeMergeRecord(repo, name+forkPointersSuffix, forkPointers{Start: start, Clone: clone[:min(len(clone), forkCloneKept)]})
}

// newTo is the objects that are not in seen, never nil.
func newTo(seen, objects []string) []string {
	return append([]string{}, distinct(slices.Concat(seen, objects))[len(distinct(seen)):]...)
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
	return recordForkPointersWithin(ctx, repository, forkLookLimit)
}

// recordForkPointersWithin is recordForkPointers with another limit. A fork that it does not read in time is
// unread.
func recordForkPointersWithin(parent context.Context, repository string, limit time.Duration) (unreadable unreadForks, err error) {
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
	ctx, cancel := context.WithTimeout(parent, limit)
	defer cancel()
	// What a fork fetched can be another fork's work, so that fork's own commits come first. While one is unread,
	// every payload waits anyway, and the forks that fetched wait with it.
	proven := map[string]bool{}
	for _, fetched := range []fetchedUse{fetchedLater, fetchedProves} {
		var later [][2]string
		for _, fork := range forks {
			err := lookAtFork(ctx, parent, limit, repository, fork[0], fork[1], "", fetched, proven)
			var broken unreadFork
			if errors.As(err, &broken) {
				unreadable = append(unreadable, broken)
			} else if errors.Is(err, errForkFetched) {
				later = append(later, fork)
			} else if err != nil {
				return nil, err
			}
		}
		if len(unreadable) > 0 {
			break
		}
		forks = later
	}
	return unreadable, nil
}

// fetchedUse says what a look does in a fork that has new commits of the project.
type fetchedUse int

const (
	fetchedLater  fetchedUse = iota // nothing, and return errForkFetched
	fetchedProves                   // take them for proof
	fetchedNoProof
)

var errForkFetched = errors.New("the fork has new commits of the project")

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
	look := func(use fetchedUse) error {
		limited, cancel := context.WithTimeout(ctx, PayloadTimeLimit)
		defer cancel()
		return lookAtFork(limited, ctx, PayloadTimeLimit, repo, repo, name, onto, use, map[string]bool{})
	}
	err := look(fetchedLater)
	if errors.Is(err, errForkFetched) {
		if _, err := recordForkPointers(ctx, repo); err != nil {
			return err
		}
		// Only an unread fork has kept that from reading this one.
		err = look(fetchedNoProof)
	}
	return err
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

// forkLookLimit bounds one look at all forks of a project, since sessions wait for it. Only a person's coop lfs,
// and a rebase, a land or a removal of that fork, take longer. Tests make it shorter.
var forkLookLimit = 10 * time.Second

// slowLook is the least time after which a look at an unread fork is not simply done again.
const slowLook = time.Second

// unreadLooks is the last look at each fork that was slow and left it unread, by its folder. The looks with
// forkLookLimit then leave it alone for 3 times as long as that look took, and for 30 times while it has the same
// tips. A box can make its fork slow to read, and every session of the project looks.
var unreadLooks = struct {
	sync.Mutex
	at map[string]unreadLook
}{at: map[string]unreadLook{}}

type unreadLook struct {
	tips string
	took time.Duration
	end  time.Time
	err  unreadFork
}

func (l unreadLook) within(times int) bool {
	return l.took > 0 && time.Since(l.end) < time.Duration(times)*l.took
}

// errSameTips ends a look at a fork that unreadLooks leaves alone.
var errSameTips = errors.New("the fork is as unread as before")

// lookAtFork is readForkCommits within limit, which ctx has and parent has not.
func lookAtFork(ctx, parent context.Context, limit time.Duration, repository, folder, name, onto string, use fetchedUse, proven map[string]bool) error {
	ws, brief := Workspace(folder, name), limit == forkLookLimit
	unreadLooks.Lock()
	last := unreadLooks.at[ws]
	unreadLooks.Unlock()
	if brief && last.within(3) {
		return last.err
	}
	start, seen := time.Now(), ""
	err := readForkCommits(ctx, repository, folder, name, onto, use, proven, func(tips string) bool {
		seen = tips
		return brief && last.tips == tips && last.within(30)
	})
	if errors.Is(err, errSameTips) {
		return last.err
	}
	if err != nil && ctx.Err() != nil && parent.Err() == nil && !errors.Is(err, ErrWithheldLFSUnreadable) {
		late := fmt.Errorf("reading its commits took longer than %s", limit)
		if brief {
			late = fmt.Errorf("%w; coop lfs takes more time for it", late)
		}
		err = unreadFork{folder, name, late}
	}
	unreadLooks.Lock()
	defer unreadLooks.Unlock()
	var broken unreadFork
	if errors.As(err, &broken) && time.Since(start) >= min(slowLook, limit) {
		unreadLooks.at[ws] = unreadLook{seen, time.Since(start), time.Now(), broken}
	} else if err == nil {
		delete(unreadLooks.at, ws)
	}
	return err
}

// readForkCommits puts on record the pointers in fork name's new commits whose payloads the fork does not
// have. Only the project's commits that are older than the fork's can prove that such a payload is the
// project's own file (listAbsentLFS): a newer one may be the fork's, pulled or squashed. The error is an
// unreadFork for everything that a box can cause, or errForkFetched. proven is the payloads that got a proof from
// the forks read just before. same says that the look can stop at
// these tips, with errSameTips.
func readForkCommits(ctx context.Context, repository, folder, name, onto string, use fetchedUse, proven map[string]bool, same func(tips string) bool) error {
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
	record, found, err := readForkPointers(folder, name)
	if err != nil {
		return unread(err)
	}
	if !holdsRepository(ws) {
		if found {
			return unread(errors.New("its folder has no .git"))
		}
		return ctx.Err() // no fork of co:op's
	}
	refs, tips, look, err := forkTips(ctx, ws)
	if err != nil {
		return unread(err)
	}
	if len(tips) == 0 {
		if len(record.Start) > 0 {
			return unread(errors.New("its repository lost all commits"))
		}
		return nil // no commit yet
	}
	if found && record.Tips == look && (onto == "" || slices.Contains(record.Seen, onto)) {
		return nil
	}
	if same(look) {
		return errSameTips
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
	shown := forkLook{ws: ws, bases: bases, known: record.Fetched}
	seen := slices.Concat(bases, record.Clone, record.Fetched, record.Seen)
	if found { // else co:op sees the start now, and what the project does not have of it proves nothing
		seen = append(seen, record.Start...)
	}
	if !record.Untrusted {
		shown.known = append(slices.Clone(record.Start), record.Fetched...)
	}
	fetched, tags, err := fetchedCommits(ctx, repository, name, refs, seen)
	if err != nil {
		return unread(err)
	}
	if len(fetched) > 0 && use == fetchedLater {
		return errForkFetched
	}
	record.Clone = append(record.Clone, newTo(record.Clone, tags)...)
	record.Clone = record.Clone[:min(len(record.Clone), forkCloneKept)]
	if shown.work, err = forkCommits(ctx, ws, tips, fetched, slices.Concat(seen, record.Start, tags), seen); err != nil {
		return unread(err)
	}
	if use == fetchedNoProof {
		fetched = nil
		for i := range shown.work {
			shown.work[i].from = nil
		}
	}
	if err := listForkPointers(ctx, repository, shown, proven); err != nil {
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
	record.Fetched = distinct(append(fetched, record.Fetched...))
	record.Fetched = record.Fetched[:min(len(record.Fetched), forkFetched)]
	record.Seen = newTo(slices.Concat(record.Start, record.Clone, record.Fetched), append(tips, record.Seen...))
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

// forkTips is what every ref of the fork and every checkout of its repository names, with HEAD and the branches
// among the first, and a digest of it. A person can push any of them. A repository without a commit has none. refs
// is the refs with a name, as object and name.
func forkTips(ctx context.Context, ws string) (refs [][2]string, tips []string, digest string, err error) {
	out, err := gitOutputContext(ctx, ws, "show-ref", "--head")
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && len(exit.Stderr) == 0 {
		err = nil // no ref
	}
	if err != nil {
		return nil, nil, "", err
	}
	for line := range strings.Lines(out) {
		if commit, name, _ := strings.Cut(strings.TrimSpace(line), " "); ValidObjectID(commit) {
			refs = append(refs, [2]string{commit, name})
			tips = append(tips, commit)
		}
	}
	others, err := worktreeTips(ws)
	if err != nil {
		return nil, nil, "", fmt.Errorf("read its linked worktrees: %w", err)
	}
	tips = distinct(append(tips, others...))
	return refs, tips, fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(slices.Sorted(slices.Values(tips)), " ")))), nil
}

// worktreeFilesLimit bounds what a box can make co:op read in worktreeTips.
const worktreeFilesLimit = 10_000

// worktreeTips is what the linked worktrees of the repository at ws name on their own: a detached HEAD, and refs
// such as refs/worktree and refs/bisect. The trusted Git view leaves them out.
func worktreeTips(ws string) ([]string, error) {
	_, common, err := gitDirsOf(ws)
	if err != nil {
		return nil, err
	}
	store, err := safefile.OpenRoot(common)
	if err != nil {
		return nil, err
	}
	defer store.Close()
	var tips []string
	files := 0
	read := func(path string) error {
		if files++; files > worktreeFilesLimit {
			return errors.New("too many files")
		}
		data, err := safefile.ReadRegular(store, path, 4096)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		text := strings.TrimSpace(string(data))
		if target, symbolic := strings.CutPrefix(text, "ref:"); symbolic && strings.HasPrefix(strings.TrimSpace(target), "refs/") {
			return nil // that ref is read itself
		}
		text = strings.ToLower(text) // Git reads both
		if !ValidObjectID(text) {
			return fmt.Errorf("%q names no commit", path)
		}
		tips = append(tips, text)
		return nil
	}
	list := func(path string) ([]os.DirEntry, error) {
		folder, err := safefile.OpenDir(store, path)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		defer folder.Close()
		return folder.ReadDir(-1)
	}
	var refs func(folder string) error
	refs = func(folder string) error {
		entries, err := list(folder)
		for _, entry := range entries {
			path := filepath.Join(folder, entry.Name())
			switch {
			case strings.HasPrefix(entry.Name(), ".") || strings.HasSuffix(entry.Name(), ".lock"):
				// Git takes neither for a ref.
			case entry.IsDir():
				err = errors.Join(err, refs(path))
			default:
				err = errors.Join(err, read(path))
			}
		}
		return err
	}
	trees, err := list("worktrees")
	for _, tree := range trees {
		if tree.IsDir() {
			folder := filepath.Join("worktrees", tree.Name())
			err = errors.Join(err, read(filepath.Join(folder, "HEAD")), refs(filepath.Join(folder, "refs")))
		}
	}
	return tips, err
}

// fetchedCommits is the new commits that the fork shows as fetched from the project and that a local branch of the
// project has, and the new tags that both have. The fork's own work can be in such a branch too, by a pull. It is
// then on other refs of the fork, so only a remote-tracking branch with the name of a project branch or such a tag
// counts. A box can write those refs itself, but the project gets its commit only later, and then it is seen.
func fetchedCommits(ctx context.Context, repository, fork string, refs [][2]string, seen []string) (commits, tags []string, err error) {
	old := map[string]bool{}
	for _, commit := range seen {
		old[commit] = true
	}
	candidates := map[string]string{} // project ref -> object in the fork
	for _, ref := range refs {
		object, name := ref[0], ref[1]
		if old[object] {
			continue
		}
		if remote, ok := strings.CutPrefix(name, "refs/remotes/"); ok {
			// The fork's own branch gets there by a push.
			if _, branch, _ := strings.Cut(remote, "/"); branch != fork && !strings.HasPrefix(branch, "review/") {
				candidates["refs/heads/"+branch] = object
			}
		} else if strings.HasPrefix(name, "refs/tags/") {
			candidates[name] = object
		}
	}
	if len(candidates) == 0 {
		return nil, nil, nil
	}
	out, err := gitOutputContext(ctx, repository, "for-each-ref", "--format=%(refname) %(objectname) %(*objectname)", "refs/heads", "refs/tags")
	if err != nil {
		return nil, nil, err
	}
	var branches []string
	for line := range strings.Lines(out) {
		fields := strings.Fields(line)
		if strings.HasPrefix(fields[0], "refs/heads/") && !strings.HasPrefix(fields[0], "refs/heads/review/") {
			branches = append(branches, "^"+fields[1])
		}
		object := candidates[fields[0]]
		if object == "" {
			continue
		}
		if strings.HasPrefix(fields[0], "refs/tags/") {
			if object != fields[1] {
				continue
			}
			tags = append(tags, object)
			object = fields[len(fields)-1]
		}
		if !old[object] {
			commits = append(commits, object)
		}
	}
	if commits, err = existingCommits(ctx, repository, commits); err != nil || len(commits) == 0 {
		return nil, tags, err
	}
	missing, err := revList(ctx, repository, append(slices.Clone(commits), branches...))
	if err != nil {
		return nil, nil, err
	}
	return slices.DeleteFunc(commits, func(commit string) bool { return slices.Contains(missing, commit) }), tags, nil
}

// revList is the lines of git rev-list for the revisions, of which some can be missing.
func revList(ctx context.Context, repository string, revisions []string, options ...string) ([]string, error) {
	list, err := GitCommand(ctx, repository, slices.Concat([]string{"rev-list", "--ignore-missing"}, options, []string{"--stdin"})...)
	if err != nil {
		return nil, err
	}
	list.Stdin = strings.NewReader(strings.Join(revisions, "\n") + "\n")
	out, err := list.Output()
	if err != nil {
		return nil, errors.Join(err, ctx.Err())
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n"), nil
}

func without(commits []string) []string {
	out := make([]string, 0, len(commits))
	for _, commit := range distinct(commits) {
		out = append(out, "^"+commit)
	}
	return out
}

// forkWork is commits of a fork that go back to the same commits of the project, from, among those that it fetched.
type forkWork struct{ commits, from []string }

// forkWorkKept bounds the groups. The commits of further ones have no proof.
const forkWorkKept = 32

// forkCommits is the fork's own commits, without those of seen. The commits of fetched that no earlier look saw are
// the ones not in before.
func forkCommits(ctx context.Context, ws string, tips, fetched, seen, before []string) ([]forkWork, error) {
	from := map[string][]string{}
	if len(fetched) > 0 {
		project, err := revList(ctx, ws, append(slices.Clone(fetched), without(before)...))
		if err != nil {
			return nil, err
		}
		for _, commit := range project {
			from[commit] = []string{commit}
		}
	}
	lines, err := revList(ctx, ws, slices.Concat(tips, without(slices.Concat(seen, fetched))), "--topo-order", "--reverse", "--parents")
	if err != nil {
		return nil, err
	}
	work := []forkWork{{}}
	groups := map[string]int{"": 0}
	for _, line := range lines {
		commits := strings.Fields(line)
		if len(commits) == 0 {
			continue
		}
		var bases []string
		for _, parent := range commits[1:] {
			bases = append(bases, from[parent]...)
		}
		slices.Sort(bases)
		bases = slices.Compact(bases)
		from[commits[0]] = bases
		key := strings.Join(bases, " ")
		group, known := groups[key]
		if !known && len(work) < forkWorkKept {
			group = len(work)
			groups[key] = group
			work = append(work, forkWork{from: bases})
		}
		work[group].commits = append(work[group].commits, commits[0])
	}
	return work, nil
}

// forkLook is what one look at the fork at ws shows. known and bases are the project's commits that the fork started
// from or fetched before, and was put on.
type forkLook struct {
	ws           string
	work         []forkWork
	known, bases []string
}

// listForkPointers reads the pointers that the fork's commits add. proven is that of readForkCommits.
func listForkPointers(ctx context.Context, repository string, look forkLook, proven map[string]bool) error {
	stores, err := openForkLFSStores(look.ws)
	if err != nil {
		stores = nil // a box can break its own, and then shows no payload
	}
	defer closeLFSStores(stores)
	absent := map[string]int64{}
	proof := map[string][]string{} // what every commit that names the payload goes back to
	fork := map[string]bool{}
	for _, work := range look.work {
		if len(work.commits) == 0 {
			continue // Git would show HEAD
		}
		for _, commit := range work.commits {
			fork[commit] = true
		}
		if err := visitAddedLFSBlobs(ctx, look.ws, strings.Join(work.commits, "\n")+"\n", []string{"--no-walk=unsorted", "--stdin"},
			func(_ string, data []byte) error {
				for oid, size := range lfsPayloads(data) {
					if oid == emptyLFSPayload {
						continue
					}
					if _, held := lfsStoreWith(ctx, stores, LFSPointer{OID: oid, Size: size}); size < 0 || !held {
						if _, again := absent[oid]; !again {
							proof[oid] = work.from
						}
						proof[oid] = slices.DeleteFunc(slices.Clone(proof[oid]), func(commit string) bool { return !slices.Contains(work.from, commit) })
						absent[oid] = size
					}
				}
				return ctx.Err()
			}); err != nil {
			return err
		}
	}
	if len(absent) == 0 {
		return nil
	}
	known, bases := look.known, look.bases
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
			if err := visitLFSBlobs(ctx, repository, commit, nil, nil, func(pointer LFSPointer) error {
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
		groups := map[string]map[string]int64{}
		for oid, size := range absent {
			key := strings.Join(proof[oid], " ")
			if groups[key] == nil {
				groups[key] = map[string]int64{}
			}
			groups[key][oid] = size
		}
		for from, group := range groups {
			found := map[string][]string{}
			if err := listAbsentLFS(ctx, repository, found, nil, group, fork, [][]string{own, slices.Concat(known, strings.Fields(from))}); err != nil {
				return err
			}
			for oid, commits := range found {
				earlier, listed := record.withheld[oid]
				switch {
				case !listed:
					record.withheld[oid] = commits
					proven[oid] = len(commits) > 0
				case len(commits) == 0 && proven[oid]:
					// The commit that proved it for the other fork can be this fork's, pulled.
					record.withheld[oid] = nil
				default:
					// As listAbsentLFS does for one that is on the list.
					record.withheld[oid] = slices.DeleteFunc(slices.Clone(earlier), func(commit string) bool { return fork[commit] })
				}
			}
		}
		return nil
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
