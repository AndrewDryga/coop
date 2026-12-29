package forkspace

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/safefile"
)

// CheckoutMoved reports a successful read of a different tip. A failed
// Git command is never a signal to try another revision.
type CheckoutMoved struct{ Head string }

func (CheckoutMoved) Error() string {
	return "the project changed while preparing the checkout. Try again after the commit finishes"
}

// CopyCheckGit builds a new store for a check, without visiting loose files in
// the live object directory, sharing writable objects or running a checkout.
// Keep the exact index (including sparse paths), refs and shallow boundary.
// The caller supplies actual working files and discards dst on any error.
func CopyCheckGit(ctx context.Context, source, dst, head string, withheld func(string) bool) error {
	if !ValidObjectID(head) {
		return errors.New("invalid check commit")
	}
	return copyCheckGit(ctx, "", source, dst, head, withheld, nil, nil)
}

// CopyCheckGitWithConfig projects only the linked config bytes the
// checkout admission already verified. The target is never reopened.
func CopyCheckGitWithConfig(ctx context.Context, source, dst, head string, withheld func(string) bool, config []byte) error {
	if !ValidObjectID(head) || config == nil {
		return errors.New("invalid linked checkout")
	}
	return copyCheckGit(ctx, "", source, dst, head, withheld, config, nil)
}

// CopyCheckModule accepts only a populated checkout belonging to super.
// An empty head selects the working module's current commit, including a
// detached commit not yet staged in the parent.
func CopyCheckModule(ctx context.Context, super, source, dst, head string, withheld func(string) bool) error {
	return copyModule(ctx, super, source, dst, head, withheld, nil)
}

func copyModule(ctx context.Context, super, source, dst, head string, withheld func(string) bool, module *moduleSnapshot) error {
	if super == "" || head != "" && !ValidObjectID(head) {
		return errors.New("invalid private module source")
	}
	info, err := os.Lstat(filepath.Join(source, ".git"))
	if err != nil || !info.Mode().IsRegular() && !info.IsDir() {
		return errors.Join(errors.New("missing or redirected module marker"), err)
	}
	return copyCheckGit(ctx, super, source, dst, head, withheld, nil, module)
}

func copyCheckGit(ctx context.Context, super, source, dst, head string, withheld func(string) bool, linkedConfig []byte, module *moduleSnapshot) error {
	view, err := snapshotGitSource(ctx, source, linkedConfig, module, false)
	if err != nil {
		return err
	}
	defer os.RemoveAll(view.dir)
	if super != "" {
		// Discovery can walk up to a parent if a marker vanishes.
		// Check the store we actually pinned, before packing any objects.
		root, err := filepath.EvalSymlinks(source)
		if err != nil || view.gitDir != view.commonDir {
			return errors.Join(errors.New("invalid module store"), err)
		}
		if view.gitDir != filepath.Join(root, ".git") {
			git, common, err := resolveGitDirs(super, true, module.read)
			if err != nil || !within(view.gitDir, filepath.Join(git, "modules")) && !within(view.gitDir, filepath.Join(common, "modules")) {
				return errors.Join(errors.New("module outside its parent store"), err)
			}
			if err := checkSubmoduleWith(root, view.gitDir, module.read); err != nil {
				return err
			}
		}
	}
	if err := copyObservationIndex(ctx, view); err != nil {
		return err
	}
	env := view.observationEnv(pinnedTransferEnv())
	if head == "" {
		data, err := TrustedGitCommand(ctx, source, env, "rev-parse", "--verify", "HEAD^{commit}").Output()
		head = string(bytes.TrimSuffix(data, []byte("\n")))
		if err != nil || !ValidObjectID(head) {
			return errors.Join(errors.New("invalid working module commit"), err)
		}
	}
	if err := TrustedGitCommand(ctx, source, env, "update-index", "--no-split-index", "--no-fsmonitor", "--no-untracked-cache", "--force-write-index").Run(); err != nil {
		return fmt.Errorf("normalize check index: %w", err)
	}
	// Never materialize a withheld tracked path, even briefly. Mark only
	// those paths absent in this disposable index. ReviewStatusCommand
	// will expose a later write there even if skip-worktree remains set.
	if withheld != nil {
		var paths bytes.Buffer
		list := TrustedGitCommand(ctx, source, env, "ls-files", "-z")
		if err := VisitGitRecords(list, func(name string) error {
			if withheld(name) {
				if paths.Len()+len(name)+1 > 16<<20 {
					return errors.New("too many withheld check paths")
				}
				paths.WriteString(name)
				paths.WriteByte(0)
			}
			return nil
		}); err != nil {
			return err
		}
		if paths.Len() > 0 {
			update := TrustedGitCommand(ctx, source, env, "update-index", "--skip-worktree", "-z", "--stdin")
			update.Stdin = &paths
			if err := update.Run(); err != nil {
				return fmt.Errorf("mark hidden check inputs: %w", err)
			}
		}
	}
	var requested string
	if module != nil && module.target != head {
		// An initialized module may be detached with a parent-requested
		// revision reachable only by its object ID. Keep it when local.
		if err := TrustedGitCommand(ctx, source, env, "rev-parse", "--quiet", "--verify", module.target+"^{commit}").Run(); err == nil {
			requested = module.target
		}
	}
	if err := copyGitStore(ctx, source, filepath.Join(dst, ".git"), view, env, requested); err != nil {
		return err
	}
	if actual, err := ObserveGit(ctx, dst, "rev-parse", "--verify", "HEAD^{commit}"); err != nil || string(actual) != head+"\n" {
		if super == "" && err == nil {
			if tip := strings.TrimSuffix(string(actual), "\n"); ValidObjectID(tip) {
				return CheckoutMoved{Head: tip}
			}
		}
		if super == "" && err != nil {
			if _, empty, confirm := UnbornBranch(ctx, dst); confirm == nil && empty == head {
				return nil
			}
		}
		return errors.Join(errors.New("check checkout no longer at the expected commit"), err)
	}
	return nil
}

func privatePackEnv(view *gitView, env []string, packs string) []string {
	// Git writes temporary packs inside its object directory before a
	// rename. Keep both on the destination filesystem. The pinned view's
	// link supplies read-only objects, even if its path contains a colon.
	alternate := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(filepath.Join(view.dir, "objects"))
	return append(slices.Clip(env), "GIT_OBJECT_DIRECTORY="+filepath.Dir(packs), `GIT_ALTERNATE_OBJECT_DIRECTORIES="`+alternate+`"`)
}

func copyGitStore(ctx context.Context, source, metadata string, view *gitView, env []string, requested string) error {
	if err := os.Mkdir(metadata, 0700); err != nil {
		return err
	}
	packs := filepath.Join(metadata, "objects", "pack")
	if err := os.MkdirAll(packs, 0700); err != nil {
		return err
	}
	env = privatePackEnv(view, env, packs)
	// Reuse existing deltas. Compress loose objects quickly on the first
	// checkout, before idle maintenance has had a chance to pack them.
	pack := TrustedGitCommand(ctx, source, env, "pack-objects", "--quiet", "--revs", "--all", "--indexed-objects", "--window=0", "--compression=1", "--delta-base-offset", filepath.Join(packs, "pack"))
	if requested != "" {
		pack.Stdin = strings.NewReader(requested + "\n")
	}
	if err := pack.Run(); err != nil {
		return errors.Join(ctx.Err(), fmt.Errorf("pack check history: %w", err))
	}
	if err := os.Remove(filepath.Join(view.dir, "objects")); err != nil {
		return err
	}
	if err := os.CopyFS(metadata, os.DirFS(view.dir)); err != nil {
		return err
	}
	if filepath.Base(metadata) == ".git" {
		return ValidateIndependentGit(filepath.Dir(metadata))
	}
	return validateIndependentStore(metadata, filepath.WalkDir)
}

// CopyCheckFile clones an already admitted regular file to an unpublished
// directory. A failed clone may fall back to a bounded copy, never a hardlink.
func CopyCheckFile(root *os.File, rel, dst string, admitted func(os.FileInfo) bool) error {
	src, before, err := safefile.OpenAdmittedRegular(root, rel)
	if err != nil {
		return err
	}
	defer src.Close()
	if !admitted(before) {
		return errors.New("check input replaced")
	}
	if err := cloneWritableFile(src, dst); err != nil {
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		_, err = io.CopyN(out, src, before.Size())
		if err := errors.Join(err, out.Close()); err != nil {
			return err
		}
	}
	after, err := src.Stat()
	if err != nil {
		return err
	}
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || before.Mode() != after.Mode() {
		return errors.New("check input changed")
	}
	return os.Chmod(dst, before.Mode().Perm())
}

// SeedWorkingGit restores local ignores and available LFS payloads to a
// fresh working copy. A partial cache is normal. Verify every payload
// against a pointer in the actual checkout before making it available.
// head is the revision CopyCheckGit has just confirmed dst is on: the
// empty tree for a branch with no commit.
func SeedWorkingGit(ctx context.Context, source, dst, head string, visible func(string) bool) error {
	_, common, err := gitDirsOf(source)
	if err != nil {
		return err
	}
	return seedWorkingStore(ctx, source, dst, common, head, visible, source)
}

// isEmptyTree reports whether id is the empty tree in either object format.
func isEmptyTree(id string) bool {
	return id == fmt.Sprintf("%x", sha1.Sum([]byte("tree 0\x00"))) || id == fmt.Sprintf("%x", sha256.Sum256([]byte("tree 0\x00")))
}

// seedWorkingStore is SeedWorkingGit with the source's common Git folder given. An empty head asks
// dst for its own.
func seedWorkingStore(ctx context.Context, source, dst, common, head string, visible func(string) bool, records ...string) error {
	if head == "" {
		id, err := ObserveGit(ctx, dst, "rev-parse", "--verify", "HEAD^{commit}")
		if err != nil {
			return err
		}
		head = strings.TrimSuffix(string(id), "\n")
	}
	if !isEmptyTree(head) {
		// A delegate checks that HEAD matches the last local reflog entry,
		// including before its first command. Start an independent log. Copying
		// host entries would disclose other work and name unreachable objects.
		if !ValidObjectID(head) {
			return errors.New("invalid starting revision for the private reflog")
		}
		logs := filepath.Join(dst, ".git", "logs")
		if err := os.Mkdir(logs, 0700); err != nil {
			return err
		}
		entry := fmt.Sprintf("%s %s co:op <checkout@localhost> %d +0000\tprivate checkout\n", strings.Repeat("0", len(head)), head, time.Now().Unix())
		if err := os.WriteFile(filepath.Join(logs, "HEAD"), []byte(entry), 0600); err != nil {
			return err
		}
	}
	if visible != nil {
		data, err := readCheckoutExclude(source, common, visible)
		if err != nil {
			return err
		}
		if len(data) != 0 {
			info := filepath.Join(dst, ".git", "info")
			if err := os.Mkdir(info, 0700); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(info, "exclude"), data, 0600); err != nil {
				return err
			}
		}
	}
	src, err := os.OpenRoot(common)
	if err != nil {
		return err
	}
	defer src.Close()
	if _, err := src.Stat("lfs/objects"); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	var withheld []withheldPayloads
	for _, repository := range records {
		listed, err := readWithheldLFS(ctx, repository)
		if err != nil {
			return err
		}
		withheld = append(withheld, listed)
	}
	to, err := openLFSMetadata(dst)
	if err != nil {
		return err
	}
	defer to.Close()
	return visitTreeLFSPointers(ctx, dst, head, func(p LFSPointer) error {
		if slices.ContainsFunc(withheld, func(record withheldPayloads) bool { return record.has(p.OID) }) {
			return nil
		}
		name := lfsMetadataObjectPath(p.OID)
		if _, err := src.Stat(name); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		if lfsFileMatches(ctx, to, name, p) {
			return nil
		}
		return copyLFSFile(ctx, src, name, to, name, 0600, p, nil)
	})
}

// SessionConfig preserves the position of visible include directives among
// the data settings already admitted to a private checkout. Only the box
// reads includes. Host observations still use the data-only projection.
func SessionConfig(ctx context.Context, raw, initial []byte, visible func(string) bool) ([]byte, error) {
	if !bytes.Contains(bytes.ToLower(raw), []byte("[include")) {
		return initial, nil
	}
	records, err := gitConfigRecords(ctx, raw)
	if err != nil {
		return nil, err
	}
	base, err := projectGitRecords(records)
	if err != nil || !bytes.Equal(base, initial) {
		return nil, errors.Join(err, errors.New("repository settings changed while opening session"))
	}
	return renderSessionConfig(records, false, func(value string) (string, bool) { return value, visible(value) }), nil
}

func renderSessionConfig(records [][]byte, projectData bool, resolve func(string) (string, bool)) []byte {
	var out bytes.Buffer
	for _, entry := range gitConfigEntries(records) {
		key, value := entry[0], entry[1]
		section, name := splitGitConfigKey(key)
		if section == "" || name == "" || !safeGitConfigValue(value) {
			continue
		}
		if key == "include.path" || strings.HasPrefix(key, "includeif.") && strings.HasSuffix(key, ".path") {
			var ok bool
			value, ok = resolve(value)
			if !ok || !safeGitConfigValue(value) {
				continue
			}
		} else if !trustedGitConfigKey(key) && !(projectData && strings.HasPrefix(key, "project.")) {
			continue
		}
		fmt.Fprintf(&out, "%s\n\t%s = %s\n", section, name, quoteGitConfigValue(value))
	}
	return out.Bytes()
}
