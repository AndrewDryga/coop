package forkspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/AndrewDryga/coop/internal/safefile"
)

// ObserveGit runs an observation against a fresh trusted metadata snapshot. Unlike
// operational GitCommand, it never reconciles a cached HEAD or refreshes the real
// index. Callers must use observation-only commands: the object store is shared.
func ObserveGit(ctx context.Context, repository string, args ...string) ([]byte, error) {
	cmd, cleanup, err := observationGitCommand(ctx, repository, args...)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	output, err := cmd.Output()
	return output, errors.Join(err, ctx.Err())
}

// VisitTreeDelta streams one raw change at a time without invoking
// worktree filters, rename detection or an external diff.
func VisitTreeDelta(ctx context.Context, repo, before, after string, visit func(header, name string) error) error {
	if !ValidObjectID(before) || !ValidObjectID(after) {
		return errors.New("invalid comparison commits")
	}
	cmd, cleanup, err := observationGitCommand(ctx, repo, "diff-tree", "-r", "-z", "--raw", "--no-abbrev",
		"--no-renames", "--no-ext-diff", "--no-textconv", "--ignore-submodules=dirty", before, after, "--")
	if err != nil {
		return err
	}
	defer cleanup()
	var header string
	if err := VisitGitRecords(cmd, func(row string) error {
		if header == "" {
			if !strings.HasPrefix(row, ":") {
				return errors.New("invalid Git change header")
			}
			header = row[1:]
			return nil
		}
		err := visit(header, row)
		header = ""
		return err
	}); err != nil {
		return err
	}
	if header != "" {
		return errors.New("missing Git change path")
	}
	return nil
}

// ObserveBlob writes an unfiltered committed blob to a bounded review writer.
func ObserveBlob(ctx context.Context, repo, object string, destination io.Writer) error {
	if !ValidObjectID(object) {
		return errors.New("invalid review blob")
	}
	cmd, cleanup, err := observationGitCommand(ctx, repo, "cat-file", "blob", object)
	if err != nil {
		return err
	}
	defer cleanup()
	cmd.Stdout = destination
	return errors.Join(cmd.Run(), ctx.Err())
}

// ObserveCheckoutBlob streams Git's built-in checkout conversion from a fresh
// non-executing view. Drivers, includes and external attributes are unavailable;
// native EOL/ident/encoding conversion still matches the publication checkout.
func ObserveCheckoutBlob(ctx context.Context, repository, object, path string, destination io.Writer) error {
	if !ValidObjectID(object) {
		return errors.New("invalid checkout blob")
	}
	cmd, cleanup, err := snapshotCommand(ctx, repository, observeCheckout, "cat-file", "--filters", "--path="+path, object)
	if err != nil {
		return err
	}
	defer cleanup()
	cmd.Stdout = destination
	return errors.Join(cmd.Run(), ctx.Err())
}

func copyObservationIndex(ctx context.Context, view *gitView) error {
	root, err := safefile.OpenRoot(view.gitDir)
	if err != nil {
		return err
	}
	return errors.Join(copyObservationIndexFrom(ctx, view, root), root.Close())
}

func copyObservationIndexFrom(ctx context.Context, view *gitView, root *os.File) error {
	// The copy keeps git off the box-writable index, so a FIFO there cannot stall it; its limit
	// keeps a box from making Coop write a terabyte of holes out in full.
	err := copyGitMetadataFile(ctx, root, "index", filepath.Join(view.dir, "index"), gitStoreFileLimit)
	var tooLarge *gitFileTooLargeError
	if errors.As(err, &tooLarge) {
		// Index version 4 compresses the paths, which git documents as 30-50% smaller on large repositories.
		err = fmt.Errorf("%w; if it should, `git update-index --index-version 4` in the repository writes a smaller one", err)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil // a new repository has no index yet
	}
	if err == nil {
		err = view.splitIndex(ctx, root, true)
	}
	return err
}

func (v *gitView) observationEnv(base []string) []string {
	return append(v.envFrom(base), "GIT_INDEX_FILE="+filepath.Join(v.dir, "index"))
}

func observationGitCommand(ctx context.Context, repository string, args ...string) (*exec.Cmd, func(), error) {
	return snapshotCommand(ctx, repository, observeWorktree, args...)
}

type observationMode uint8

const (
	observeWorktree observationMode = iota
	observeCheckout
	observeIndex
	observeLocalChanges
)

// StatusSnapshotCommand pins the staged entries and attributes together.
// Use the returned command's environment for the companion reads in
// RunLFSStatus and call cleanup once the stream and those reads have ended.
func StatusSnapshotCommand(ctx context.Context, repository string, env []string) (*exec.Cmd, func(), error) {
	return ReviewStatusCommand(ctx, repository, env, "--no-renames", "--ignore-submodules=all")
}

// ReviewStatusCommand includes changes hidden by the index flags of an
// existing file. Close the private snapshot after all output has been read.
func ReviewStatusCommand(ctx context.Context, repository string, env []string, options ...string) (*exec.Cmd, func(), error) {
	args := append([]string{"status", "--porcelain=v2", "--untracked-files=all", "-z"}, options...)
	return snapshotCommandWithEnv(ctx, repository, observeLocalChanges, env, args...)
}

func snapshotCommand(ctx context.Context, repository string, mode observationMode, args ...string) (*exec.Cmd, func(), error) {
	return snapshotCommandWithEnv(ctx, repository, mode, IndependentGitEnv(), args...)
}

func (view *gitView) copyExclude(repository string) error {
	exclude, err := readCheckoutExclude(repository, view.commonDir, nil)
	if err != nil || exclude == nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(view.dir, "info"), 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(view.dir, "info", "exclude"), exclude, 0o600)
}

func snapshotCommandWithEnv(ctx context.Context, repository string, mode observationMode, env []string, args ...string) (_ *exec.Cmd, _ func(), err error) {
	view, err := fsckGitView(ctx, repository)
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(view.dir) }
	defer func() {
		if err != nil {
			cleanup()
		}
	}()
	if mode == observeCheckout {
		if err = includeTrustedCheckoutConfig(ctx, view); err != nil {
			return nil, nil, err
		}
	}
	if err := copyObservationIndex(ctx, view); err != nil {
		return nil, nil, err
	}
	if mode == observeLocalChanges {
		if err := view.revealLocalChanges(ctx); err != nil {
			return nil, nil, fmt.Errorf("check local Git changes: %w", err)
		}
	}
	// Tracked entries are independent of the repository's ignore rules.
	if mode != observeIndex {
		if err := view.copyExclude(repository); err != nil {
			return nil, nil, err
		}
	}
	cmd := TrustedGitCommand(ctx, repository, view.observationEnv(env), args...)
	return cmd, cleanup, nil
}

// CheckReviewOutput checks paths outside the tracked tree without letting
// a disposable gate's local config or info/exclude hide new source files.
// Stop at the first result instead of collecting an unbounded listing.
func CheckReviewOutput(ctx context.Context, repo string) error {
	cmd, cleanup, err := snapshotCommand(ctx, repo, observeIndex, "ls-files", "--others", "--exclude-per-directory=.gitignore", "-z")
	if err != nil {
		return err
	}
	defer cleanup()
	cmd.Stdout = unexpectedReviewOutput{}
	return cmd.Run()
}

type unexpectedReviewOutput struct{}

func (unexpectedReviewOutput) Write([]byte) (int, error) {
	return 0, errors.New("project checks left untracked output")
}

// ImportIsolatedObjects is the first publication effect. Only objects cross from
// retained custody; source refs and operational HEAD recovery do not participate.
func ImportIsolatedObjects(ctx context.Context, source, repository, commit string) error {
	if !ValidObjectID(commit) {
		return errors.New("invalid publication commit")
	}
	src, err := pinnedSourceView(ctx, source)
	if err != nil {
		return err
	}
	defer os.RemoveAll(src.dir)
	dst, err := fsckGitView(ctx, repository)
	if err != nil {
		return err
	}
	defer os.RemoveAll(dst.dir)
	cmd := TrustedGitCommand(ctx, repository, dst.envFrom(pinnedTransferEnv()),
		"fetch", "--quiet", "--no-write-fetch-head", "--no-tags", "--recurse-submodules=no", "--", src.dir, commit)
	return errors.Join(cmd.Run(), ctx.Err())
}

// CheckoutIsolatedTree advances files/index before the recorded target ref. A
// failure can leave a partial checkout: callers must retain the forward journal,
// never reset, stash, delete index.lock, or treat this as atomic publication.
func CheckoutIsolatedTree(ctx context.Context, repository, before, publication string) error {
	if !ValidObjectID(before) || !ValidObjectID(publication) {
		return errors.New("invalid isolated publication target")
	}
	view, err := fsckGitView(ctx, repository)
	if err != nil {
		return err
	}
	defer os.RemoveAll(view.dir)
	if err := includeTrustedCheckoutConfig(ctx, view); err != nil {
		return err
	}
	if err := checkGitPublicationDir(view.gitDir); err != nil {
		return err
	}
	if err := view.checkLiveIndex(ctx); err != nil {
		return err
	}
	// read-tree expects refreshed stat data. The caller already verifies all bytes
	// semantically; -q leaves unchanged hydrated LFS entries alone without filters.
	refresh := TrustedGitCommand(ctx, repository, view.envFrom(IndependentGitEnv()),
		"update-index", "-q", "--refresh", "--ignore-submodules")
	if output, err := refresh.CombinedOutput(); err != nil {
		if len(output) > 4096 {
			output = output[len(output)-4096:]
		}
		return errors.Join(fmt.Errorf("refresh isolated index: %w: %s", err, strings.TrimSpace(string(output))), ctx.Err())
	}
	cmd := TrustedGitCommand(ctx, repository, view.envFrom(IndependentGitEnv()),
		"read-tree", "--no-sparse-checkout", "--no-recurse-submodules", "-u", "-m", before, publication)
	output, runErr := cmd.CombinedOutput()
	if len(output) > 4096 {
		output = output[len(output)-4096:]
	}
	if runErr != nil {
		return errors.Join(fmt.Errorf("checkout isolated tree: %w: %s", runErr, strings.TrimSpace(string(output))), ctx.Err())
	}
	return ctx.Err()
}

// ErrGitIndexLocked is a worktree whose index another Git command holds.
var ErrGitIndexLocked = errors.New("the Git index is locked")

// GitOperationError identifies a paused operation in the target worktree.
type GitOperationError struct{ Name string }

func (e *GitOperationError) Error() string {
	return "a " + e.Name + " is in progress in this repository"
}

// CheckGitPublication refuses to mix a new publication with an unfinished
// operation in this worktree. The index can already be clean, and a private
// Git view may omit the sequencer or a lock held by another process.
func CheckGitPublication(repo string) error {
	dir, _, err := gitDirsOf(repo)
	if err != nil {
		return err
	}
	return checkGitPublicationDir(dir)
}

// PendingBranchRebase distinguishes an interrupted rebase of the fork's
// own branch from other pending work. In particular, git am uses the same
// directory as rebase --apply. No command from that directory is executed.
func PendingBranchRebase(repo, branch string) (bool, error) {
	dir, _, err := gitDirsOf(repo)
	if err != nil {
		return false, err
	}
	root, err := safefile.OpenRoot(dir)
	if err != nil {
		return false, err
	}
	defer root.Close()
	found := false
	for _, name := range slices.Concat(checkoutOperations, []string{"index.lock"}) {
		_, err := safefile.LstatMode(root, name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		switch name {
		case "index.lock":
			return false, ErrGitIndexLocked
		case "rebase-apply", "rebase-merge":
			if found {
				return false, errors.New("ambiguous rebase state")
			}
		default:
			return false, &GitOperationError{Name: gitOperations[name]}
		}
		state, err := safefile.OpenDir(root, name)
		if err != nil {
			return false, err
		}
		defer state.Close()
		if name == "rebase-apply" {
			if _, err := safefile.LstatMode(state, "applying"); !errors.Is(err, os.ErrNotExist) {
				return false, errors.New("cannot resume a rebase while applying mail")
			}
		}
		head, err := safefile.ReadRegular(state, "head-name", gitPointerLimit)
		if err != nil {
			return false, err
		}
		if branch == "" || strings.TrimSuffix(string(head), "\n") != "refs/heads/"+branch {
			return false, errors.New("the pending rebase is not on the fork branch")
		}
		found = true
	}
	return found, nil
}

func checkGitPublicationDir(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return checkOperationMarkers(root, slices.Concat(checkoutOperations, []string{"index.lock"}))
}

func checkOperationMarkers(root *os.Root, names []string) error {
	for _, name := range names {
		_, err := root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("cannot check Git operation state: %w", err)
		}
		if name == "index.lock" {
			return ErrGitIndexLocked
		}
		return &GitOperationError{Name: gitOperations[name]}
	}
	return nil
}

// ObserveReplacements pins the mapping a host client may apply to otherwise
// unchanged object IDs. Never refresh the working index for this observation.
func ObserveReplacements(ctx context.Context, repo string) ([sha256.Size]byte, error) {
	view, err := snapshotGitView(ctx, repo, nil)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	defer os.RemoveAll(view.dir)
	return replacementDigest(ctx, repo, view.observationEnv(IndependentGitEnv()))
}

func replacementDigest(ctx context.Context, repo string, env []string) (digest [sha256.Size]byte, err error) {
	replacements := sha256.New()
	list := TrustedGitCommand(ctx, repo, env, "for-each-ref", "--sort=refname", "--format=%(refname)%00%(objectname)%00%(symref)", "refs/replace/")
	list.Stdout = replacements
	if err := list.Run(); err != nil {
		return digest, err
	}
	replacements.Sum(digest[:0])
	return digest, nil
}

// ObserveReviewBase fingerprints the checkout a host file approval will
// affect. Read HEAD and the requested index entries from the same private
// snapshot. Never refresh the actual index or run a worktree filter.
func ObserveReviewBase(ctx context.Context, repo string, paths []string, linkedConfig []byte, fold bool) (string, error) {
	return observeBase(ctx, repo, paths, linkedConfig, fold, false, nil)
}

// ObserveSourceBase detects branch moves and changes to any staged entry,
// without considering an index refresh a change. A matching fingerprint
// cannot identify operations that only update working files.
func ObserveSourceBase(ctx context.Context, repo string) (string, error) {
	if err := CheckGitPublication(repo); err != nil {
		return "", err
	}
	return observeBase(ctx, repo, nil, nil, false, true, nil)
}

// SourceIndex describes the non-index checkout identity (including HEAD)
// and names that cannot participate in independent working-file saves.
// All three observations use a single private copy of the real index.
type SourceIndex struct {
	Checkout string
	Staged   []string
	Skipped  []string `json:",omitempty"`
	Flagged  []string `json:",omitempty"`
}

func ObserveSourceIndex(ctx context.Context, repo string) (string, SourceIndex, error) {
	return ObserveSourceIndexChange(ctx, repo, "", "")
}

type sourceObservation struct {
	SourceIndex
	previous, editorBase string
}

// ObserveSourceIndexChange always fingerprints a fresh view. If it differs
// from previous, read staged and skipped names from that very same view.
// An unchanged fingerprint returns a zero SourceIndex.
// For live editor saves only, compare the checkout at editorBase if the
// branch advanced. The full transfer fingerprint always uses the real tip.
func ObserveSourceIndexChange(ctx context.Context, repo, previous, editorBase string) (string, SourceIndex, error) {
	index := sourceObservation{previous: previous, editorBase: editorBase}
	if err := CheckGitPublication(repo); err != nil {
		return "", SourceIndex{}, err
	}
	full, err := observeBase(ctx, repo, nil, nil, false, true, &index)
	return full, index.SourceIndex, err
}

// maxSourceIndexNames bounds the bytes of the names a SourceIndex lists.
const maxSourceIndexNames = 8 << 20

// indexFlags picks the entries with a flag out of ls-files -v --stage -z as the bytes pass by: the
// flag, a space and the name, which is what ls-files -v -z prints for them.
type indexFlags struct {
	partial []byte
	rows    []string
	bytes   int
	err     error
}

func (f *indexFlags) Write(data []byte) (int, error) {
	n := len(data)
	for {
		record, rest, ended := bytes.Cut(data, []byte{0})
		// An unflagged entry is skipped in place. So is the rest once the names exceed the budget:
		// capture then lists none of them.
		if ended && len(f.partial) == 0 {
			f.add(record)
		} else if f.partial = append(f.partial, record...); ended {
			f.add(f.partial)
			f.partial = f.partial[:0]
		}
		if !ended {
			return n, nil
		}
		data = rest
	}
}

func (f *indexFlags) add(record []byte) {
	if bytes.HasPrefix(record, []byte("H ")) || f.err != nil || f.bytes > maxSourceIndexNames {
		return
	}
	entry, name, ok := bytes.Cut(record, []byte{'\t'})
	if !ok || len(name) == 0 || len(entry) < 3 || entry[1] != ' ' {
		f.err = errors.New("invalid index flags")
		return
	}
	f.rows = append(f.rows, string(entry[:2])+string(name))
	f.bytes += len(name)
}

// capture fills index from a view observeBase has just fingerprinted. flags holds the flagged
// entries of that same private index, which the fingerprint listed already.
func (index *SourceIndex) capture(ctx context.Context, repo string, env []string, base string, flags *indexFlags) error {
	if err := flags.err; err != nil {
		return err
	}
	if len(flags.partial) != 0 {
		return errors.New("invalid index flags")
	}
	budget := maxSourceIndexNames
	add := func(name string) {
		if index.Checkout == "" {
			return
		}
		budget -= len(name)
		if len(index.Staged) >= 100000 || budget < 0 || !utf8.ValidString(name) || !filepath.IsLocal(name) || name == "." || filepath.Clean(name) != name {
			// Large sparse indexes can flag every omitted file. Keep
			// the full fingerprint and skip only the per-path shortcut.
			*index = SourceIndex{}
			return
		}
		index.Staged = append(index.Staged, name)
	}
	// Include intent-to-add (even an empty blob), unmerged rows, skip-
	// worktree and assume-unchanged flags. Use literal NUL-delimited names.
	staged := TrustedGitCommand(ctx, repo, env, "diff-index", "--cached", "--no-ext-diff", "--no-textconv", "--no-renames", "--name-only", "-z", base, "--")
	if err := VisitGitRecords(staged, func(name string) error { add(name); return nil }); err != nil {
		return err
	}
	for _, row := range flags.rows {
		if index.Checkout != "" {
			if row[0] == 'S' || row[0] == 's' {
				index.Skipped = append(index.Skipped, row[2:])
			} else {
				index.Flagged = append(index.Flagged, row[2:])
			}
		}
		add(row[2:])
	}
	return nil
}

// gitInputRoot is the folder that a link in gitDir, the Git folder of repo, may not lead out of, and
// where gitDir is in it.
func gitInputRoot(repo, gitDir string) (base, rel string, err error) {
	rel, err = filepath.Rel(repo, gitDir)
	if err == nil && !filepath.IsLocal(rel) {
		// Linked worktrees have a separate, reciprocally validated Git directory.
		return gitDir, ".", nil
	}
	return repo, rel, err
}

func observeBase(ctx context.Context, repo string, paths []string, linkedConfig []byte, fold, whole bool, index *sourceObservation) (string, error) {
	view, err := snapshotGitView(ctx, repo, linkedConfig)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(view.dir)
	if err := copyObservationIndex(ctx, view); err != nil {
		return "", err
	}
	operation, err := reviewOperation(view.gitDir)
	if err != nil {
		return "", err
	}
	sum := sha256.New()
	enc := json.NewEncoder(sum)
	for _, dir := range []string{view.gitDir, view.commonDir} {
		var st unix.Stat_t
		if err := unix.Lstat(dir, &st); err != nil {
			return "", err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return "", os.ErrInvalid
		}
		_ = enc.Encode([]any{dir, st.Dev, st.Ino})
	}
	head, err := os.ReadFile(filepath.Join(view.dir, "HEAD"))
	if err != nil {
		return "", err
	}
	_ = enc.Encode(head)
	// Sparse settings belong in the full transfer and review fingerprint.
	// Changing them need not stall live saves inside the cone. The separate
	// identity for those saves still binds both stores, HEAD and replacements.
	stores := sum.Sum(nil)
	if len(view.sparseConfig) > 0 {
		_ = enc.Encode(view.sparseConfig)
	}
	// Worktree-specific sparse settings can change without touching HEAD.
	base, rel, err := gitInputRoot(repo, view.gitDir)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return "", err
	}
	defer root.Close()
	for _, name := range []string{"config.worktree", "info/sparse-checkout"} {
		data, err := readCheckoutInput(base, filepath.Join(rel, name), gitConfigLimit, nil)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		_ = enc.Encode([]any{err == nil, data})
	}
	env := view.observationEnv(IndependentGitEnv())
	// Both readers operate on the same private copy of HEAD and refs.
	var refs sync.WaitGroup
	var digest [sha256.Size]byte
	var digestErr error
	refs.Go(func() { digest, digestErr = replacementDigest(ctx, repo, env) })
	tip, err := TrustedGitCommand(ctx, repo, env, "rev-parse", "--verify", "--quiet", "HEAD").Output()
	refs.Wait()
	if err != nil {
		// A symbolic HEAD in a new repository can still have staged files.
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || !bytes.HasPrefix(head, []byte("ref: ")) {
			return "", err
		}
	}
	// A commit on this branch need only invalidate the review when it
	// changes a reviewed path. HEAD itself still binds the branch name.
	_ = enc.Encode(len(tip) > 0)
	if whole {
		_ = enc.Encode(tip)
		if operation != nil {
			return "", errors.New("unfinished Git operation")
		}
	}
	// MERGE_HEAD names the incoming commit. The same merge restarted
	// against a new parent can otherwise reuse the original review.
	if operation != nil {
		_ = enc.Encode([]any{"operation", operation, tip})
	}
	// Our commands ignore replacements. A host tool can see different
	// contents under an unchanged object ID. Bind logical replacements
	// only, so packing refs and creating unrelated tags stay invisible.
	if digestErr != nil {
		return "", digestErr
	}
	if digest != sha256.Sum256(nil) {
		_ = enc.Encode([]any{"replacements", digest[:]})
	}
	prefix := ":(literal)"
	if fold {
		prefix = ":(literal,icase)"
	}
	// Bound argument size even when reviewing a large tree of new skill files.
	batches := slices.Chunk(paths, 64)
	if whole {
		batches = slices.Values([][]string{nil})
	}
	var flags indexFlags
	for batch := range batches {
		var names []string
		for _, path := range batch {
			if !filepath.IsLocal(path) || path == "." || filepath.Clean(path) != path {
				return "", os.ErrInvalid
			}
			names = append(names, prefix+path)
		}
		// ls-files represents intent-to-add as a staged empty blob. Ask
		// Git what would actually be committed, even on an unborn branch.
		queries := [][]string{
			{"ls-files", "-v", "--stage", "-z", "--"},
			{"diff", "--cached", "--ita-invisible-in-index", "--no-ext-diff", "--no-textconv", "--no-renames", "--raw", "--no-abbrev", "-z", "--"},
		}
		// Both readers use the same private index. Hash their streams
		// independently, preserving the fingerprint's original order.
		var readers sync.WaitGroup
		var hashes [2][]byte
		var failures [2]error
		for i, args := range queries {
			readers.Go(func() {
				cmd := TrustedGitCommand(ctx, repo, env, append(args, names...)...)
				hash := sha256.New()
				cmd.Stdout = hash
				if i == 0 && index != nil {
					cmd.Stdout = io.MultiWriter(hash, &flags)
				}
				failures[i] = cmd.Run()
				hashes[i] = hash.Sum(nil)
			})
		}
		readers.Wait()
		for i, err := range failures {
			if err != nil {
				return "", err
			}
			_ = enc.Encode(hashes[i])
		}
	}
	full := hex.EncodeToString(sum.Sum(nil))
	if index != nil && full != index.previous {
		identity := sha256.New()
		identityTip := tip
		if base := index.editorBase; base != "" && len(tip) != 0 && string(tip) != base+"\n" {
			// Keep the saved identity format, including for parked editors.
			// A different branch, store or replacement ref still won't match.
			if ValidObjectID(base) && TrustedGitCommand(ctx, repo, env, "merge-base", "--is-ancestor", base, "HEAD").Run() == nil {
				identityTip = []byte(base + "\n")
			}
		}
		_ = json.NewEncoder(identity).Encode([]any{stores, identityTip, digest})
		index.Checkout = hex.EncodeToString(identity.Sum(nil))
		// diff-index includes intent-to-add paths, which git diff --cached
		// can silently omit. Keep that behavior on an unborn branch too.
		base := "HEAD"
		if len(tip) == 0 {
			tree, err := TrustedGitCommand(ctx, repo, env, "hash-object", "-t", "tree", "--stdin").Output()
			base = strings.TrimSuffix(string(tree), "\n")
			if err != nil || !ValidObjectID(base) {
				return "", errors.Join(err, errors.New("cannot identify unstaged paths on a new branch"))
			}
		}
		if err := index.capture(ctx, repo, env, base, &flags); err != nil {
			return "", err
		}
	}
	after, err := reviewOperation(view.gitDir)
	if err != nil {
		return "", err
	}
	if !bytes.Equal(operation, after) {
		return "", errors.New("the Git operation changed during review")
	}
	if _, err := root.Lstat(filepath.Join(rel, "index.lock")); !errors.Is(err, os.ErrNotExist) {
		return "", ErrGitIndexLocked
	}
	return full, ctx.Err()
}

// A host-file approval can be part of resolving a conflict. Keep that
// possible, but require a fresh decision if the operation state changes.
// Only the current worktree owns these files. No instruction text is shown,
// interpreted, or passed to Git.
func reviewOperation(dir string) ([]byte, error) {
	root, err := safefile.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	sum := sha256.New()
	enc := json.NewEncoder(sum)
	active := false
	// Merge messages can contain a large list of paths. Stream their
	// contents into the digest and bound all operation inputs together.
	left := int64(64 << 20)
	record := func(folder *os.File, name string) error {
		file, err := safefile.OpenRegular(folder, name)
		if err != nil {
			return err
		}
		defer file.Close()
		h := sha256.New()
		n, err := io.Copy(h, io.LimitReader(file, left+1))
		if err != nil {
			return err
		}
		left -= n
		if left < 0 {
			return errors.New("the paused Git operation is too large to review")
		}
		return enc.Encode([]any{name, [sha256.Size]byte(h.Sum(nil))})
	}
	for _, name := range checkoutOperations {
		_, err := safefile.LstatMode(root, name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		active = true
		for _, file := range operationCompanions[name] {
			if err := record(root, file); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
		files := operationFiles[name]
		if len(files) == 0 {
			if err := record(root, name); err != nil {
				return nil, err
			}
			continue
		}
		sub, err := safefile.OpenDir(root, name)
		if err != nil {
			return nil, err
		}
		defer sub.Close()
		_ = enc.Encode(name)
		for _, file := range files {
			if err := record(sub, file); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
	}
	if !active {
		return nil, nil
	}
	return sum.Sum(nil), nil
}

// IgnoredPaths returns the names that the repository's ignore rules cover.
// A tracked file is never ignored.
func IgnoredPaths(ctx context.Context, repo string, names []string) (map[string]bool, error) {
	ignored := map[string]bool{}
	if len(names) == 0 {
		return ignored, nil
	}
	cmd, cleanup, err := observationGitCommand(ctx, repo, "check-ignore", "-z", "--stdin")
	if err != nil {
		return nil, err
	}
	defer cleanup()
	// The prefix keeps a name such as ":(top)x" from being read as a pattern.
	cmd.Stdin = strings.NewReader("./" + strings.Join(names, "\x00./") + "\x00")
	out, err := cmd.Output()
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) { // 1 means none is ignored
		return nil, errors.Join(err, ctx.Err())
	}
	for name := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		ignored[strings.TrimPrefix(name, "./")] = true
	}
	return ignored, nil
}

// IgnoredFolders returns the folders that the repository's ignore rules cover
// and that hold no tracked file, not even one Git no longer finds on disk.
func IgnoredFolders(ctx context.Context, repo string, names []string) (map[string]bool, error) {
	// The slash says it is a folder, also when repo does not have it.
	folders := make([]string, len(names))
	for i, name := range names {
		folders[i] = name + "/"
	}
	found, err := IgnoredPaths(ctx, repo, folders)
	if err != nil {
		return nil, err
	}
	ignored := map[string]bool{}
	for name := range found {
		ignored[strings.TrimSuffix(name, "/")] = true
	}
	delete(ignored, "")
	tracked := func(names ...string) (bool, error) {
		args := []string{"ls-files", "--cached", "-z", "--"}
		for _, name := range names {
			args = append(args, ":(literal,icase)"+name)
		}
		found, err := ObserveGit(ctx, repo, args...)
		return len(found) != 0, err
	}
	// Each call copies the index, so ask about many folders at once. Only an
	// answer that some file is tracked needs one call for each folder.
	for some := range slices.Chunk(slices.Sorted(maps.Keys(ignored)), 200) {
		if found, err := tracked(some...); err != nil {
			return nil, err
		} else if !found {
			continue
		}
		for _, name := range some {
			if found, err := tracked(name); err != nil {
				return nil, err
			} else if found {
				delete(ignored, name)
			}
		}
	}
	return ignored, nil
}

// IgnoreInputs uses a fresh, inert view for the index. Only names with a
// hidden component can be exceptions to the checkout's hidden-file policy.
// A trailing slash distinguishes a gitlink from a tracked file.
func IgnoreInputs(ctx context.Context, repo string, linkedConfig []byte) (tracked []string, exclude []byte, err error) {
	gitDir, commonDir, err := gitDirsOf(repo)
	if err != nil {
		// An unusable .git pointer supplies no authority. Still apply the
		// worktree's own rules, with no tracked exceptions.
		if info, e := os.Lstat(filepath.Join(repo, ".git")); e == nil && info.Mode().IsRegular() {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	exclude, err = readCheckoutExclude(repo, commonDir, nil)
	if err != nil {
		return nil, nil, err
	}
	if !gitCanUse(gitDir, commonDir) {
		return nil, exclude, nil
	}
	view, err := snapshotGitView(ctx, repo, linkedConfig)
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(view.dir)
	if err := copyObservationIndex(ctx, view); err != nil {
		return nil, nil, err
	}
	cmd := TrustedGitCommand(ctx, repo, view.observationEnv(IndependentGitEnv()), "ls-files", "--stage", "-z")
	budget := 16 << 20
	err = VisitGitRecords(cmd, func(record string) error {
		entry, name, ok := strings.Cut(record, "\t")
		if !ok || name == "" {
			return errors.New("malformed tracked name in Git index")
		}
		if strings.HasPrefix(entry, "160000 ") {
			name += "/"
		}
		if strings.HasPrefix(name, ".") || strings.Contains(name, "/.") {
			budget -= len(name) + 1
			if budget < 0 {
				return errors.New("tracked hidden names exceed the filesystem policy budget")
			}
			tracked = append(tracked, name)
		}
		return nil
	})
	return tracked, exclude, errors.Join(err, ctx.Err())
}

func readCheckoutExclude(repo, commonDir string, visible func(string) bool) ([]byte, error) {
	// Git may keep info as a link into the checkout. Never follow it
	// outside that checkout or outside a linked worktree's common dir.
	base, file := commonDir, "info/exclude"
	if sameFile(commonDir, filepath.Join(repo, ".git")) {
		base, file = repo, ".git/info/exclude"
	} else if visible != nil {
		check := visible
		visible = func(rel string) bool { return check(".git/" + rel) }
	}
	exclude, err := readCheckoutInput(base, file, 1<<20, visible)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return exclude, err
}

// UnbornBranch proves that HEAD names an absent local branch. The empty
// tree is only a comparison base in the repository's own object format.
// Do not create a ref, a synthetic commit or a reflog entry.
func UnbornBranch(ctx context.Context, repo string) (string, string, error) {
	data, err := ObserveGit(ctx, repo, "symbolic-ref", "--no-recurse", "HEAD")
	branch := strings.TrimSuffix(string(data), "\n")
	if err != nil || !strings.HasPrefix(branch, "refs/heads/") {
		return "", "", errors.Join(err, errors.New("expected a new local branch"))
	}
	if _, err := ObserveGit(ctx, repo, "check-ref-format", branch); err != nil {
		return "", "", err
	}
	_, err = ObserveGit(ctx, repo, "show-ref", "--verify", "--quiet", branch)
	var exit *exec.ExitError
	if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() != 1 {
		return "", "", errors.Join(err, errors.New("could not confirm an empty branch"))
	}
	tree, err := ObserveGit(ctx, repo, "hash-object", "-t", "tree", "--stdin")
	empty := strings.TrimSuffix(string(tree), "\n")
	if err != nil || !ValidObjectID(empty) {
		return "", "", errors.Join(err, errors.New("could not identify the empty tree"))
	}
	return branch, empty, nil
}
