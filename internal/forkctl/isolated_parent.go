package forkctl

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/ui"
)

type isolatedParent struct {
	Repo     string   `json:"repo"`
	Metadata []string `json:"metadata"`
	Target   string   `json:"target"`
	Head     string   `json:"head"`
	Tree     string   `json:"tree"`
	Index    string   `json:"index"`
	Content  string   `json:"content"`
}

// isolatedTreeEntry is one file of a tree. size is the blob's size when the tree was listed with
// sizes (isolatedSizedTree), -1 for a submodule there, and 0 otherwise.
type isolatedTreeEntry struct {
	mode, object, path string
	size               int64
}

// The states of the parent a publication will not start from that a person can fix at once: detached,
// locked, or different from its last commit (parentDirtyError). parentRefusal draws them for the one
// who ran the merge. Their own text is plain and does not say "parent", since a fork's workspace is
// read the same way.
var errParentDetached = errors.New("the checkout is not on a branch")

type parentLockedError struct{ lock string }

func (e *parentLockedError) Error() string { return "Git has a lock file at " + e.lock }

// parentRefusal is the block for a parent that is detached, locked or different from its last commit,
// or nil for any other error. journaled says an interrupted publication's journal is kept, so the
// block says not to reset. A parent that differs then is the interrupted merge's own half-made state
// as much as a person's edit, so that case keeps the recovery text, which tells no one to commit or
// stash.
func parentRefusal(err error, journaled bool) *ui.UsageError {
	kept := ""
	if journaled {
		kept = "\nco:op kept the journal of the interrupted merge. Do not reset your project. Fix this, then run the merge again."
	}
	var operation *forkspace.GitOperationError
	var locked *parentLockedError
	var dirty *parentDirtyError
	switch {
	case errors.As(err, &dirty) && !journaled:
		return parentDirtyBlock(dirty)
	case errors.As(err, &operation):
		return ui.CommandFailed("Git has an unfinished operation",
			"Finish the "+operation.Name+" in this checkout before merging the fork."+kept,
			[2]string{"Check Git:", "git status"})
	case errors.Is(err, errParentDetached):
		return ui.CommandFailed("Your project is not on a branch",
			"A merge puts the fork's commits on the branch your project has checked out, and HEAD is detached."+kept,
			[2]string{"", "Check out that branch (git switch <branch>), then merge again."})
	case errors.As(err, &locked):
		rows := [][2]string{{"Check Git:", "pgrep -lx git"}}
		if quoted, ok := ui.ShellWord(locked.lock); ok {
			rows = append(rows, [2]string{"Remove it:", "rm " + quoted})
		}
		return ui.CommandFailed("Git has a lock file in your project",
			locked.lock+" exists, so co:op cannot tell whether a Git command is still changing your project.\n"+
				"If one is running, wait for it to finish. If none is, the lock is left over and safe to remove.\n"+
				"co:op never removes it for you."+kept, rows...)
	}
	return nil
}

// observeContext lets observed reuse Git's parse of the same config bytes: every call reads the
// repository's files again, and a merge would otherwise start Git about thirty times to parse them.
// It lives as long as the process and keeps the parses of at most four configs.
var observeContext = forkspace.WithConfigRecords(context.Background())

func observed(repo string, args ...string) (string, error) {
	output, err := forkspace.ObserveGit(observeContext, repo, args...)
	return strings.TrimSuffix(string(output), "\n"), err
}

func isolatedTree(repo, commit string) ([]isolatedTreeEntry, error) {
	return listIsolatedTree(repo, commit, false, false)
}

// isolatedSizedTree is isolatedTree with each blob's size, which costs Git a lookup per blob: the
// history scan reads it instead of asking for every changed file's size on its own.
func isolatedSizedTree(repo, commit string) ([]isolatedTreeEntry, error) {
	return listIsolatedTree(repo, commit, true, false)
}

func listIsolatedTree(repo, commit string, sized, preview bool) ([]isolatedTreeEntry, error) {
	args := []string{"ls-tree", "-r", "--full-tree", "-z", commit}
	want := 3
	if sized {
		args = []string{"ls-tree", "-r", "-l", "--full-tree", "-z", commit}
		want = 4
	}
	data, err := forkspace.ObserveGit(context.Background(), repo, args...)
	if err != nil {
		return nil, err
	}
	var entries []isolatedTreeEntry
	paths := map[string]string{}
	for _, record := range bytes.Split(data, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		header, path, ok := strings.Cut(string(record), "\t")
		fields := strings.Fields(header)
		if !ok || len(fields) != want || !forkspace.ValidObjectID(fields[2]) || !safeCheckoutPath(path, preview) {
			return nil, errors.New("isolated publication has an invalid or reserved Git tree path")
		}
		if fields[0] != "100644" && fields[0] != "100755" && fields[0] != "120000" && fields[0] != "160000" {
			return nil, fmt.Errorf("isolated publication refuses tree mode %s at %q", fields[0], path)
		}
		entry := isolatedTreeEntry{mode: fields[0], object: fields[2], path: path}
		if sized {
			entry.size = -1 // a submodule's commit, which has no size here
			if fields[3] != "-" {
				if entry.size, err = strconv.ParseInt(fields[3], 10, 64); err != nil || entry.size < 0 {
					return nil, fmt.Errorf("isolated publication cannot read the size of %q", path)
				}
			}
		}
		entries = append(entries, entry)
		folded := path
		if !preview {
			folded = hostsurface.Key(path)
		}
		if old, exists := paths[folded]; exists && old != path {
			return nil, fmt.Errorf("isolated tree has case or normalization aliases %q and %q", old, path)
		}
		paths[folded] = path
	}
	for folded, path := range paths {
		parts := strings.Split(folded, "/")
		for i := 1; i < len(parts); i++ {
			if other, exists := paths[strings.Join(parts[:i], "/")]; exists {
				return nil, fmt.Errorf("isolated tree has file/ancestor aliases %q and %q", other, path)
			}
		}
	}
	return entries, nil
}

func safeCheckoutPath(path string, preview bool) bool {
	// An ordinary preview checks an existing native checkout. Only publication
	// needs portable path spellings for a different destination.
	if !filepath.IsLocal(path) || filepath.Clean(path) != path || (!preview && strings.ContainsAny(path, "\\:")) {
		return false
	}
	for _, segment := range strings.Split(path, "/") {
		normal := hostsurface.Key(segment)
		if segment == "." || segment == ".." || normal == "" || normal == ".git" || strings.HasPrefix(normal, "git~") || strings.HasPrefix(normal, ".git~") {
			return false
		}
	}
	return true
}

// Publication must not acquire automatic authority through filesystem aliases.
// Darwin folds names and ignores format characters; Windows also trims suffixes.
// Compare logical index entries and every tracked byte, not Git's stat cache or
// hidden skip/assume flags. No persistent allocator tuple becomes replay authority.
func captureIsolatedParent(repo string) (isolatedParent, error) {
	return captureIsolatedCheckout(repo, false, 0)
}

// Review previews committed history without demanding a clean shared checkout.
// Publication still captures and rechecks the complete semantic precondition.
func captureIsolatedReviewBase(repo string) (isolatedParent, error) {
	if err := forkspace.QualifyDefaultLFSStorage(context.Background(), repo); err != nil {
		return isolatedParent{}, err
	}
	canonical, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return isolatedParent{}, err
	}
	metadata, err := forkspace.GitMetadataDirectories(canonical)
	if err != nil {
		return isolatedParent{}, err
	}
	head, err := observed(canonical, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || !forkspace.ValidObjectID(head) {
		return isolatedParent{}, errors.Join(errors.New("isolated review needs a committed parent HEAD"), err)
	}
	tree, err := observed(canonical, "rev-parse", "--verify", head+"^{tree}")
	if err != nil {
		return isolatedParent{}, err
	}
	target, targetErr := observed(canonical, "symbolic-ref", "--quiet", "HEAD")
	if targetErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(targetErr, &exitErr) || exitErr.ExitCode() != 1 {
			return isolatedParent{}, targetErr
		}
	}
	return isolatedParent{Repo: canonical, Metadata: metadata, Target: target, Head: head, Tree: tree}, nil
}

func captureIsolatedCheckout(repo string, detachedAllowed bool, depth int) (isolatedParent, error) {
	return captureIsolatedCheckoutTree(repo, detachedAllowed, depth, "")
}

func captureIsolatedCheckoutTree(repo string, detachedAllowed bool, depth int, expectedCommit string) (isolatedParent, error) {
	inspection := checkoutInspection{remaining: 1024}
	return inspection.capture(repo, detachedAllowed, depth, expectedCommit)
}

type checkoutInspection struct {
	remaining  int
	disposable bool
	preview    bool // ordinary fork review permits native, private gitlinks
}

func (i *checkoutInspection) capture(repo string, detachedAllowed bool, depth int, expectedCommit string) (isolatedParent, error) {
	if depth > 16 {
		return isolatedParent{}, errors.New("isolated parent gitlinks exceed the inspection depth")
	}
	if i.disposable {
		// The gate and each gitlink were materialized as independent clones.
		// Check payload bytes against the pointer below. No cache is published
		// and no native config (including includes) is trusted in these copies.
		if depth > 0 && !i.preview {
			if err := forkspace.ValidateIndependentGit(repo); err != nil {
				return isolatedParent{}, err
			}
		}
	} else if err := forkspace.QualifyDefaultLFSStorage(context.Background(), repo); err != nil {
		return isolatedParent{}, err
	}
	canonical, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return isolatedParent{}, err
	}
	metadata, err := forkspace.GitMetadataDirectories(canonical)
	if err != nil {
		return isolatedParent{}, err
	}
	lock := filepath.Join(metadata[0], "index.lock")
	if _, err := os.Lstat(lock); !errors.Is(err, os.ErrNotExist) {
		return isolatedParent{}, errors.Join(&parentLockedError{lock}, err)
	}
	target, err := observed(canonical, "symbolic-ref", "--quiet", "HEAD")
	if target == "" && detachedAllowed {
		err = nil
	}
	if err != nil || target != "" && !strings.HasPrefix(target, "refs/heads/") {
		// `symbolic-ref --quiet` exits 1 for a detached HEAD, which says all there is to say about it.
		var exit *exec.ExitError
		if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) {
			return isolatedParent{}, fmt.Errorf("read the branch the project has checked out: %w", err)
		}
		if err := forkspace.CheckGitPublication(canonical); err != nil {
			return isolatedParent{}, err
		}
		return isolatedParent{}, errParentDetached
	}
	head, err := observed(canonical, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || !forkspace.ValidObjectID(head) {
		return isolatedParent{}, errors.Join(errors.New("isolated parent has no exact commit"), err)
	}
	if expectedCommit == "" {
		expectedCommit = head
	}
	tree, err := observed(canonical, "rev-parse", "--verify", expectedCommit+"^{tree}")
	if err != nil {
		return isolatedParent{}, err
	}
	index, err := isolatedIndex(canonical, depth > 0)
	if err != nil {
		return isolatedParent{}, err
	}
	entries, err := listIsolatedTree(canonical, expectedCommit, false, i.preview)
	if err != nil {
		return isolatedParent{}, err
	}
	var expected bytes.Buffer
	for _, entry := range entries {
		fmt.Fprintf(&expected, "%s %s 0\t%s\x00", entry.mode, entry.object, entry.path)
	}
	if !bytes.Equal(index, expected.Bytes()) {
		return isolatedParent{}, readDirtyChanges(canonical, depth > 0)
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return isolatedParent{}, err
	}
	defer root.Close()
	content := sha256.New()
	for _, entry := range entries {
		fmt.Fprintf(content, "%d:%s:%s:", len(entry.path), entry.path, entry.mode)
		if err := i.verifyTracked(canonical, root, entry, depth, content); err != nil {
			// A submodule that differs says so itself, with its own folder. Otherwise Git's own status
			// names what differs here, and a refusal Git cannot explain keeps the comparison's words.
			var nested *parentDirtyError
			if errors.As(err, &nested) {
				return isolatedParent{}, nested
			}
			if dirty := dirtyCheckout(canonical, depth > 0, entry.path); dirty != nil {
				return isolatedParent{}, dirty
			}
			return isolatedParent{}, fmt.Errorf("isolated parent tracked file %q: %w", entry.path, err)
		}
	}
	if i.preview && i.disposable {
		if err := forkspace.CheckReviewOutput(context.Background(), canonical); err != nil {
			return isolatedParent{}, err
		}
	}
	// Each observation is independent; detect a branch or index change during collection.
	endHead, err := observed(canonical, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || endHead != head {
		return isolatedParent{}, errors.Join(errors.New("parent changed while capturing isolated land"), err)
	}
	endTarget, err := observed(canonical, "symbolic-ref", "--quiet", "HEAD")
	if target == "" && endTarget == "" && detachedAllowed {
		err = nil
	}
	if err != nil || endTarget != target {
		return isolatedParent{}, errors.Join(errors.New("parent target changed while capturing isolated land"), err)
	}
	endIndex, err := isolatedIndex(canonical, depth > 0)
	if err != nil || !bytes.Equal(index, endIndex) {
		return isolatedParent{}, errors.Join(errors.New("parent index changed while capturing isolated land"), err)
	}
	// Let a real index conflict name the paths that need attention.
	// A clean index alone does not mean Git finished the operation.
	if err := forkspace.CheckGitPublication(canonical); err != nil {
		return isolatedParent{}, err
	}
	sum := sha256.Sum256(index)
	return isolatedParent{canonical, metadata, target, head, tree, fmt.Sprintf("%x", sum), fmt.Sprintf("%x", content.Sum(nil))}, nil
}

// Read flags and staged objects together, both before and after checking the
// working files. A change to skip-worktree or assume-unchanged alone leaves
// the staged object IDs unchanged. Retain the original --stage byte format
// for comparisons with commits and existing publication journals.
func isolatedIndex(repo string, nested bool) ([]byte, error) {
	tagged, err := forkspace.ObserveGit(context.Background(), repo, "ls-files", "-v", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	var flagged *parentDirtyError
	index := tagged[:0]
	for len(tagged) > 0 {
		record, rest, ok := bytes.Cut(tagged, []byte{0})
		if !ok || len(record) < 3 || record[1] != ' ' {
			return nil, errors.New("invalid tagged Git index entry")
		}
		tagged = rest
		if record[0] == 'H' {
			index = append(index, record[2:]...)
			index = append(index, 0)
			continue
		}
		if flagged == nil {
			flagged = &parentDirtyError{dir: repo, nested: nested}
		}
		// Only the first tab separates the stage from the path.
		_, name, ok := bytes.Cut(record, []byte{'\t'})
		if !ok || len(name) == 0 {
			return nil, errors.New("missing path in tagged Git index entry")
		}
		path := string(name)
		switch tag := record[0]; {
		case tag == 'M':
			if !slices.Contains(flagged.conflicts, path) {
				flagged.conflicts = append(flagged.conflicts, path)
			}
		case tag == 'S' || tag == 's':
			flagged.skipped = append(flagged.skipped, path)
			if tag == 's' {
				flagged.assumed = append(flagged.assumed, path)
			}
		case tag >= 'a' && tag <= 'z':
			flagged.assumed = append(flagged.assumed, path)
		}
	}
	if flagged != nil {
		return nil, flagged
	}
	return index, nil
}

func (i *checkoutInspection) verifyTracked(repo string, root *os.Root, entry isolatedTreeEntry, depth int, contentState hash.Hash) error {
	parts := strings.Split(entry.path, "/")
	for i := 1; i < len(parts); i++ {
		info, err := root.Lstat(strings.Join(parts[:i], "/"))
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.Join(errors.New("tracked path has a redirected or missing ancestor"), err)
		}
	}
	info, err := root.Lstat(entry.path)
	if err != nil {
		return err
	}
	if entry.mode == "160000" {
		if i.remaining == 0 {
			return errors.New("isolated parent gitlinks exceed the inspection count")
		}
		i.remaining--
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("gitlink is not a real directory")
		}
		child := filepath.Join(repo, filepath.FromSlash(entry.path))
		if i.preview {
			// An uninitialized gitlink from checkout is an empty directory.
			dir, err := root.Open(entry.path)
			if err != nil {
				return err
			}
			_, readErr := dir.Readdirnames(1)
			if err := dir.Close(); err != nil {
				return err
			}
			if readErr == io.EOF {
				return nil
			}
			if readErr != nil {
				return readErr
			}
			if err := forkspace.ValidateReviewModule(repo, child); err != nil {
				return err
			}
		}
		state, err := i.capture(child, true, depth+1, "")
		if err != nil || state.Head != entry.object {
			return errors.Join(errors.New("gitlink checkout is changed or unqualified"), err)
		}
		data, err := json.Marshal(state)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		_, _ = contentState.Write(sum[:])
		return nil
	}
	var reader io.Reader
	var size int64
	if entry.mode == "120000" {
		if info.Mode()&os.ModeSymlink == 0 {
			return errors.New("tracked symlink changed mode")
		}
		target, err := root.Readlink(entry.path)
		if err != nil {
			return err
		}
		reader, size = strings.NewReader(target), int64(len(target))
	} else {
		if !info.Mode().IsRegular() || (info.Mode().Perm()&0111 != 0) != (entry.mode == "100755") {
			return errors.New("tracked file changed mode")
		}
		file, err := root.OpenFile(entry.path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		defer file.Close()
		after, err := file.Stat()
		if err != nil || !os.SameFile(info, after) || !after.Mode().IsRegular() {
			return errors.Join(errors.New("tracked file changed while opening"), err)
		}
		reader, size = file, info.Size()
	}
	var digest hash.Hash = sha1.New()
	if len(entry.object) == 64 {
		digest = sha256.New()
	}
	fmt.Fprintf(digest, "blob %d\x00", size)
	content := sha256.New()
	n, err := io.Copy(io.MultiWriter(digest, content), reader)
	if err != nil || n != size {
		return errors.Join(errors.New("tracked content changed while reading"), err)
	}
	_, _ = contentState.Write(content.Sum(nil))
	if fmt.Sprintf("%x", digest.Sum(nil)) == entry.object {
		return nil
	}
	// A native LFS checkout contains verified payload bytes, not its committed pointer.
	if entry.mode != "120000" {
		expected := sha256.New()
		if err := forkspace.ObserveCheckoutBlob(context.Background(), repo, entry.object, entry.path, expected); err != nil {
			return fmt.Errorf("qualify native checkout conversion: %w", err)
		}
		if bytes.Equal(content.Sum(nil), expected.Sum(nil)) {
			return nil
		}
		blobSize, err := observed(repo, "cat-file", "-s", entry.object)
		count, sizeErr := strconv.ParseInt(blobSize, 10, 64)
		if err != nil || sizeErr != nil || count > 1024 {
			return errors.New("tracked content differs from the committed tree")
		}
		pointer, err := forkspace.ObserveGit(context.Background(), repo, "cat-file", "blob", entry.object)
		if err == nil && len(pointer) <= 1024 {
			oid, length, ok := forkspace.ParseLFSPointer(pointer)
			attr, attrErr := forkspace.ObserveGit(context.Background(), repo, "check-attr", "--cached", "-z", "filter", "--", entry.path)
			if ok && attrErr == nil && string(attr) == entry.path+"\x00filter\x00lfs\x00" && size == length {
				if fmt.Sprintf("%x", content.Sum(nil)) == oid {
					return nil
				}
			}
		}
	}
	return errors.New("tracked content differs from the committed tree")
}

func sameIsolatedParent(a, b isolatedParent) bool { return reflect.DeepEqual(a, b) }

func isolatedSourceUntracked(repo string, depth int, remaining *int) error {
	if depth > 16 || *remaining == 0 {
		return errors.New("isolated source exceeds recursive cleanup inspection bounds")
	}
	*remaining--
	if err := forkspace.ValidateIndependentGit(repo); err != nil {
		return err
	}
	untracked, err := forkspace.ObserveGit(context.Background(), repo, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil || len(untracked) > 0 {
		return errors.Join(errors.New("isolated source still has uncommitted work; keep the fork"), err)
	}
	head, err := observed(repo, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}
	links, err := forkspace.Gitlinks(context.Background(), repo, head)
	if err != nil {
		return err
	}
	for path := range links {
		if err := isolatedSourceUntracked(filepath.Join(repo, filepath.FromSlash(path)), depth+1, remaining); err != nil {
			return fmt.Errorf("isolated submodule %q: %w", path, err)
		}
	}
	return nil
}

func checkIsolatedIntroductions(repo, candidate, base, publication string) error {
	before, err := isolatedTree(candidate, base)
	if err != nil {
		return err
	}
	after, err := isolatedTree(candidate, publication)
	if err != nil {
		return err
	}
	existing := map[string]bool{}
	for _, entry := range before {
		existing[entry.path] = true
	}
	for _, entry := range after {
		if existing[entry.path] {
			continue
		}
		parts := strings.Split(entry.path, "/")
		for i := 1; i <= len(parts); i++ {
			path := strings.Join(parts[:i], "/")
			info, err := os.Lstat(filepath.Join(repo, filepath.FromSlash(path)))
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			if err != nil {
				return err
			}
			if existing[path] {
				break // a committed file-to-directory transition is checked by Git
			}
			if i == len(parts) || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return ui.CommandFailed("A file in your project is in the way",
					fmt.Sprintf("The fork adds %q, but %q already exists in your project and Git does not track it.", entry.path, path),
					[2]string{"", "Move or delete it, then merge again."})
			}
		}
	}
	return nil
}

// A verified checkout proves what was written, but its tree has no entries
// for deletions. On restart, preserve a file that has since reappeared.
func checkIsolatedRemovals(repo, base, publication string) error {
	before, err := isolatedTree(repo, base)
	if err != nil {
		return err
	}
	after, err := isolatedTree(repo, publication)
	if err != nil {
		return err
	}
	// A new child replaces an old file with a directory. Conversely a new
	// file at an ancestor already accounts for every old child.
	paths := make(map[string]bool, len(after))
	for _, entry := range after {
		paths[entry.path] = true
		for parent := filepath.Dir(entry.path); parent != "."; parent = filepath.Dir(parent) {
			if _, ok := paths[parent]; ok {
				break
			}
			paths[parent] = false
		}
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return err
	}
	defer root.Close()
next:
	for _, old := range before {
		if _, ok := paths[old.path]; ok {
			continue
		}
		for parent := filepath.Dir(old.path); parent != "."; parent = filepath.Dir(parent) {
			if paths[parent] {
				continue next
			}
		}
		if _, err := root.Lstat(old.path); err == nil {
			return fmt.Errorf("the merge removed %q but it is present again", old.path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
