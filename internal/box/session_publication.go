package box

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/safefile"
	"golang.org/x/sys/unix"
)

// EditorGitHeld means the working file is already in the project, but the
// session's commit also has lines the person left out of theirs.
type EditorGitHeld struct {
	Path         string
	TasksPending bool
}

func (err *EditorGitHeld) Error() string {
	msg := fmt.Sprintf("%q is up to date in the project, but your commit left out a part of your edit. Git changes stayed in the editor session", err.Path)
	if err.TasksPending {
		msg += ". Task completion is still pending"
	}
	return msg
}

// sharedEdit allows a commit of a file that also holds the person's own
// uncommitted work. It is safe when both working copies are the same file:
// publication then writes nothing, and what the person staged stays staged.
func (e *sourceEdits) sharedEdit(name string, reason error) error {
	common := e.Common[name]
	if !e.editor || len(e.conflicts) != 0 || !e.authority.allows(name) {
		return reason
	}
	for _, root := range e.roots {
		file, ok := e.readEdit(root, name)
		if !ok || !file.matches(common.Sum, common.Mode) {
			return reason
		}
	}
	if e.LeftOut[name] {
		return &EditorGitHeld{Path: name}
	}
	return nil
}

// A session has three independent results: its commits, its staging
// area and the actual files. Check each commit, not just the final diff.
// A later revert must not hide a change to an automatic startup input.
// Each changed file maps to the names Git records for it: more than one
// after a rename that changes only letter case, on a disk that folds it.
// pointers reports whether any version may be a Git LFS pointer.
func (e *sourceEdits) sessionChanges(ctx context.Context, tip string, update forkspace.ReviewedIndexUpdate) (files map[string][]string, pointers bool, err error) {
	draft := e.roots[1].Name()
	names := map[string]bool{} // and whether the project tracked it when the session began
	unborn := map[string]error{}
	budget := sourceFileBudget
	payloads := map[string]map[string]bool{}
	delta := func(before, after string) error {
		paths := map[string]bool{}
		payloads[after] = paths
		visit := func(header, name string) error {
			fields, err := sessionChange(header, name)
			if err != nil {
				return err
			}
			if len(names) >= 100000 {
				return ErrHostFilesChanged
			}
			shared := e.sharedName(name)
			if e.Outside[hostsurface.Key(name)] || e.Outside[name] || e.Outside[shared] {
				if err := e.sharedEdit(shared, fmt.Errorf("preserving an outside change to %q", name)); err != nil {
					return err
				}
			}
			if _, seen := names[name]; !seen {
				old, err := checkoutVersion(ctx, e.roots[0].Name(), fields[2], name, strings.TrimPrefix(fields[0], ":"), &budget, !e.authority.allows(name))
				original := e.Original[shared]
				if err != nil {
					return fmt.Errorf("preserving work that preceded the session at %q: %w", name, err)
				}
				if !original.matchesGit(old) && (original.Mode&0100 != old.Mode&0100 || !forkspace.MatchesHydratedLFS(ctx, e.roots[0].Name(), e.Host.Head, name, original.Sum)) {
					reason := fmt.Errorf("preserving work that preceded the session at %q", name)
					if original.Sum == "" && hardLinked(e.roots[0], shared) {
						reason = linkedInProject(shared)
					}
					if old.Sum == "" {
						// Git may record the file's earlier spelling as removed.
						unborn[name] = reason
					} else if err := e.sharedEdit(shared, reason); err != nil {
						return err
					}
				}
				names[name] = old.Sum != ""
			}
			if !e.authority.allows(name) {
				// Never use the final working bytes to approve a different
				// version in an earlier commit or in the index.
				if !e.authority.eligible(name, true) {
					return fmt.Errorf("kept %q in the private session", name)
				}
				current, ok := readSource(e.roots[1], name)
				next, err := checkoutVersion(ctx, draft, fields[3], name, fields[1], &budget, true)
				if err != nil || !ok || !(sourceVersion{current.sha256, current.mode}).matchesGit(next) {
					return errors.Join(err, fmt.Errorf("kept different versions of %q in the session", name))
				}
			}
			if fields[1] != "000000" {
				paths[name] = true
			}
			return nil
		}
		return forkspace.VisitTreeDelta(ctx, draft, before, after, visit)
	}
	if err := e.visitSessionTrees(ctx, tip, update, delta); err != nil {
		return nil, false, err
	}
	files, err = e.sessionFiles(ctx, []string{tip, update.After}, names, unborn)
	if err != nil {
		return nil, false, err
	}
	for tree, paths := range payloads {
		found, err := forkspace.PublishChangedLFS(ctx, draft, e.roots[0].Name(), tree, paths)
		if err != nil {
			return nil, false, err
		}
		pointers = pointers || found
	}
	return files, pointers, nil
}

// sessionChange splits the header of one changed path. Only an ordinary file
// at a plain project path can leave a session.
func sessionChange(header, name string) ([]string, error) {
	fields := strings.Fields(header)
	if len(fields) != 5 || !utf8.ValidString(name) || !fs.ValidPath(name) || name == "." {
		return nil, ErrHostFilesChanged
	}
	for _, mode := range []string{strings.TrimPrefix(fields[0], ":"), fields[1]} {
		switch mode {
		case "000000", "100644", "100755":
		default:
			return nil, fmt.Errorf("kept the type change to %q in the session", name)
		}
	}
	return fields, nil
}

// spellings counts how many of names tree holds.
func (e *sourceEdits) spellings(ctx context.Context, tree string, names []string) (int, error) {
	left, err := forkspace.ObserveGit(ctx, e.roots[1].Name(), append([]string{"ls-tree", "-z", "--name-only", tree, "--"}, names...)...)
	return strings.Count(string(left), "\x00"), err
}

// sessionFiles joins the names of one file. A tree that ends with two names
// a folding disk opens as one file could never be checked out there.
func (e *sourceEdits) sessionFiles(ctx context.Context, trees []string, names map[string]bool, unborn map[string]error) (map[string][]string, error) {
	groups := map[string][]string{}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		key := hostsurface.Key(name)
		groups[key] = append(groups[key], name)
	}
	files := make(map[string][]string, len(names))
	for _, group := range groups {
		for _, tree := range trees {
			if len(group) == 1 || !forkspace.ValidObjectID(tree) {
				continue
			}
			left, err := e.spellings(ctx, tree, group)
			if err != nil {
				return nil, err
			}
			if left > 1 {
				return nil, fmt.Errorf("preserving an outside change to %q", group[len(group)-1])
			}
		}
		for _, name := range group {
			shared := e.sharedName(name)
			if reason := unborn[name]; reason != nil && !slices.ContainsFunc(group, func(old string) bool { return names[old] && e.sharedName(old) == shared }) {
				if err := e.sharedEdit(shared, reason); err != nil {
					return nil, err
				}
			}
			// Two new spellings of one file have no shared name yet.
			if e.authority.profile.Fold || e.authority.profile.Normalize {
				for _, other := range group {
					if files[other] != nil && sameEntry(e.roots[0], other, shared) && sameEntry(e.roots[1], other, shared) {
						shared = other
						break
					}
				}
			}
			files[shared] = append(files[shared], name)
		}
	}
	return files, nil
}

func (e *sourceEdits) visitSessionTrees(ctx context.Context, tip string, update forkspace.ReviewedIndexUpdate, delta func(string, string) error) error {
	draft := e.roots[1].Name()
	if e.Host.Head != tip {
		args := []string{"rev-list", "--reverse", "--topo-order", "--parents", "--max-count=4097", tip}
		if !e.Host.Unborn {
			args = append(args, "^"+e.Host.Head)
		}
		history, err := forkspace.ObserveGit(ctx, draft, args...)
		if err != nil {
			return err
		}
		// A resumed merge may have multiple parents. Walk every side
		// before its merge, accepting only history rooted at our base.
		seen := map[string]bool{e.Host.Head: true}
		for row := range strings.SplitSeq(strings.TrimSpace(string(history)), "\n") {
			commit := strings.Fields(row)
			if len(commit) == 1 && e.Host.Unborn && len(seen) == 1 {
				// The first real commit has no parent. Compare it with the
				// format-specific empty tree without inventing ancestry.
				commit = append(commit, e.Host.Head)
			}
			if len(commit) < 2 || len(seen) > 4096 || seen[commit[0]] {
				return errors.New("preserving unrelated or oversized session history")
			}
			for _, parent := range commit[1:] {
				if !seen[parent] {
					return errors.New("session history does not descend from the captured checkout")
				}
			}
			if err := delta(commit[1], commit[0]); err != nil {
				return err
			}
			seen[commit[0]] = true
		}
		if !seen[tip] {
			return errors.New("session history no longer follows its original branch")
		}
	}
	if update.Before != update.After {
		if err := delta(update.Before, update.After); err != nil {
			return err
		}
	}
	return nil
}

// prepareSession runs after the last writer retires, under host ref
// authority. The initial index tree was recorded before lending the
// checkout. Keep the stopped checkout intact on any conflict.
func (e *sourceEdits) prepareSession(ctx context.Context, initial, declined string) (localPublication, error) {
	host, draft := e.roots[0].Name(), e.roots[1].Name()
	p := localPublication{Base: e.Host, OriginalBase: e.Host.Head, Phase: "prepared", sized: true}
	for _, root := range e.roots {
		if !gateDirectoryMatches(root.Name(), root) {
			return p, ErrHostFilesChanged
		}
	}
	if _, err := e.readPublication(); !errors.Is(err, os.ErrNotExist) {
		return p, errors.Join(err, errors.New("resume the saved session update first"))
	}
	if !e.Host.Folder && !forkspace.ValidObjectID(initial) {
		return p, ErrHostFilesChanged
	}
	if err := p.checked(ctx, e); err != nil {
		return p, err
	}
	private, index := e.Host, ""
	skipped := map[string]bool{}
	var err error
	if !e.Host.Folder {
		private, err = observeLocalBase(ctx, draft)
		if err != nil || private.Branch != e.Host.Branch || private.Unborn && !e.Host.Unborn {
			return p, errors.Join(err, errors.New("the session changed branches"))
		}
		index, err = forkspace.CapturePrivateIndex(ctx, draft, func(name string) error {
			if !fs.ValidPath(name) || !utf8.ValidString(name) {
				return ErrHostFilesChanged
			}
			skipped[hostsurface.Key(name)] = true
			return nil
		})
		if err != nil {
			return p, err
		}
	}
	p.TaskRequests, err = e.sessionTasks()
	if err != nil {
		return p, err
	}
	p.Tip = private.Head
	p.Staging = &forkspace.ReviewedIndexUpdate{Before: initial, After: index}
	staged, err := p.Base.staged(ctx, host)
	if err != nil {
		return p, err
	}
	// What the person no longer stages, and both folders share, is not an
	// outside edit any more.
	for name := range e.Outside {
		if !staged[hostsurface.Key(name)] && e.sharedEdit(e.sharedName(name), ErrHostFilesChanged) == nil {
			delete(e.Outside, name)
			delete(e.Received, name)
		}
	}
	names, pointers, err := e.sessionChanges(ctx, p.Tip, *p.Staging)
	if err != nil {
		return p, err
	}
	paths := map[string]string{}
	for name, spelled := range names {
		paths[hostsurface.Key(name)] = name
		for _, at := range spelled {
			if skipped[hostsurface.Key(at)] {
				return p, fmt.Errorf("kept the change to sparse path %q in the session", at)
			}
		}
	}
	// The live watcher already handled ordinary saves. Revisit only
	// files held during a Git transition and any overlapping edits.
	for _, set := range []map[string]bool{e.pending, e.conflicts} {
		for name := range set {
			name = e.sharedName(name)
			review := !e.authority.allows(name)
			if review && !e.authority.eligible(name, true) {
				continue
			}
			key := hostsurface.Key(name)
			if names[name] != nil || e.skipped.covers(name) || e.isStranded(name) {
				continue
			}
			if at := paths[key]; at != "" {
				// The watcher saw one file under two names while it was
				// being renamed.
				if (e.authority.profile.Fold || e.authority.profile.Normalize) && sameEntry(e.roots[0], at, name) && sameEntry(e.roots[1], at, name) {
					continue
				}
				return p, ErrHostFilesChanged
			}
			src, ok := readWorkingSource(e.roots[1], name, review)
			if !ok {
				if !e.sameLargeSource(name) {
					if hardLinked(e.roots[1], name) {
						return p, fmt.Errorf("preserving unverified session file %q: it has another hard link, as build tools such as Cargo make; "+
							"to keep build output out of the checkout, list its folder under box.private in .agent/project.yaml", name)
					}
					return p, fmt.Errorf("preserving unverified session file %q", name)
				}
				continue
			}
			if !src.exists && skipped[key] {
				continue
			}
			if !e.untouched(name, src) {
				names[name], paths[key] = []string{name}, name
			}
		}
	}
	// No writes remain. A live save can finish before the command
	// exits. Record that outcome for resume without assembling another
	// publication. finish still verifies the host checkout.
	if len(names) == 0 && len(p.TaskRequests) == 0 && p.Tip == p.Base.Head && initial == index {
		p.Phase = "installed"
		return p, p.save(e)
	}
	snap, err := captureSourceSnapshot(ctx, host, e.authority.profile, e.views...)
	if err != nil {
		return p, err
	}
	now, err := sourceRules(snap, e.private)
	if err != nil {
		return p, err
	}
	var owners []string
	for _, name := range slices.Sorted(maps.Keys(names)) {
		review := !e.authority.allows(name) || !now.allows(name)
		if !e.authority.eligible(name, review) || !now.eligible(name, review) || hasNestedStore(e.roots[0], name) || hasNestedStore(e.roots[1], name) {
			return p, fmt.Errorf("kept %q for session review", name)
		}
		owner := staged[hostsurface.Key(name)]
		if owner {
			if err := e.sharedEdit(name, fmt.Errorf("kept %q for session review", name)); err != nil {
				return p, err
			}
			owners = append(owners, names[name]...)
		}
		live, ok := e.readProject(name, review)
		src, found := readWorkingSource(e.roots[1], name, review)
		common := e.Common[name]
		if !ok && hardLinked(e.roots[0], name) {
			return p, linkedInProject(name)
		}
		if !ok || !found || !live.matches(common.Sum, common.Mode) {
			return p, fmt.Errorf("%w at %q", ErrHostFilesChanged, name)
		}
		item := localPath{Name: name, Owner: owner, Review: review, Before: common, After: sourceVersion{src.sha256, src.mode}}
		if spelled := names[name]; len(spelled) != 1 || spelled[0] != name {
			item.Git = spelled
		}
		p.Paths = append(p.Paths, item)
	}
	slices.SortStableFunc(p.Paths, func(a, b localPath) int { return removalsFirst(a.After, b.After) })
	if pointers {
		if err := forkspace.WithholdAbsentLFS(ctx, draft, host, p.Base.Head, p.Tip); err != nil {
			return p, err
		}
		if err := e.withheld.SaveStaged(ctx, draft, initial, index); err != nil {
			return p, err
		}
	}
	trees := []string{p.Tip, initial, index}
	if len(owners) != 0 {
		tree, err := treeWithout(ctx, draft, initial, index, owners)
		if err != nil {
			return p, err
		}
		p.Selected = &forkspace.ReviewedIndexUpdate{Before: initial, After: tree}
		trees = append(trees, tree)
	}
	imported := map[string]bool{p.Base.Head: true}
	for _, oid := range trees {
		if !imported[oid] {
			if err := forkspace.ImportIsolatedObjects(ctx, draft, host, oid); err != nil {
				return p, err
			}
			imported[oid] = true
		}
	}
	if err := p.checkSessionIndex(ctx, host); err != nil {
		return p, err
	}
	if slices.ContainsFunc(p.Paths, func(f localPath) bool { return f.Review }) {
		p.Request = randid.Hex(16)
		p.Policy = e.Policy
		p.Inputs = p.inputDigest(e.authority)
		if declined != "" && len(p.TaskRequests) == 0 && p.sessionProposal() == declined {
			return p, ErrDeclinedSession
		}
	}
	if err := p.save(e); err != nil {
		return p, err
	}
	return p, publishStep("session-prepared", nil, "")
}

// treeWithout is after with the entries before has at names. The update
// between the two trees then leaves those names alone.
func treeWithout(ctx context.Context, repo, before, after string, names []string) (string, error) {
	var gone, rows strings.Builder
	for _, name := range names {
		gone.WriteString(gitFile{}.row(name, len(before)))
	}
	for batch := range slices.Chunk(names, 64) {
		out, err := forkspace.ObserveGit(ctx, repo, append([]string{"ls-tree", "-z", before, "--"}, batch...)...)
		if err != nil {
			return "", err
		}
		for line := range strings.SplitSeq(string(out), "\x00") {
			entry, name, found := strings.Cut(line, "\t")
			fields := strings.Fields(entry)
			if !found {
				continue
			}
			if len(fields) != 3 || fields[1] != "blob" {
				return "", fmt.Errorf("kept %q for session review", name)
			}
			rows.WriteString(gitFile{fields[0], fields[2]}.row(name, len(before)))
		}
	}
	return forkspace.ReplaceTreeEntries(ctx, repo, after, []byte(gone.String()+rows.String()))
}

// Bind a decline to the proposed update, independent of the random request
// key. This only suppresses a duplicate invitation. It never grants approval.
func (p localPublication) sessionProposal() string {
	data, _ := json.Marshal([]any{p.Base, p.Tip, p.Staging, p.Paths, p.Policy, p.Inputs})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// linkedInProject says why a session's change to name cannot be published.
func linkedInProject(name string) error {
	return fmt.Errorf("kept the change to %q in the session: the file has another hard link in the project, as build tools such as Cargo make; "+
		"to keep build output out of the checkout, list its folder under box.private in .agent/project.yaml", name)
}

// hardLinked reports whether name is a file with a second name, which no sync carries.
func hardLinked(root *os.File, name string) bool {
	dir, leaf, err := openParentAt(root, name, false)
	if err != nil {
		return false
	}
	defer dir.Close()
	var st unix.Stat_t
	return unix.Fstatat(int(dir.Fd()), leaf, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG && st.Nlink > 1
}

// A file too large for the live relay is harmless if both copies
// still match. Stream the comparison without following links.
func (e *sourceEdits) sameLargeSource(name string) bool {
	var first sourceVersion
	var size int64
	for i, root := range e.roots {
		dir, leaf, err := openParentAt(root, name, false)
		if err != nil {
			return false
		}
		defer dir.Close()
		f, err := safefile.OpenRegular(dir, leaf)
		if err != nil {
			return false
		}
		defer f.Close()
		var before, after unix.Stat_t
		if unix.Fstat(int(f.Fd()), &before) != nil || before.Nlink != 1 || before.Size <= maxHostFileBytes {
			return false
		}
		if i == 1 && (before.Size != size || fs.FileMode(before.Mode) != first.Mode) {
			return false
		}
		size = before.Size
		sum := sha256.New()
		if n, err := io.CopyN(sum, f, before.Size); err != nil || n != before.Size || unix.Fstat(int(f.Fd()), &after) != nil || before.Ctim != after.Ctim || !sameNamedFile(dir, leaf, int(f.Fd())) {
			return false
		}
		version := sourceVersion{hex.EncodeToString(sum.Sum(nil)), fs.FileMode(before.Mode)}
		if i == 1 && version != first {
			return false
		}
		first = version
	}
	return true
}
