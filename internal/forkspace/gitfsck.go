package forkspace

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/AndrewDryga/coop/internal/safefile"
)

// RunGitFsck checks objects and references without reflogs. Unlike the operational
// view, its refs directory is a real snapshot: modern Git's reference verifier
// refuses a symlink at that root. It never reconciles HEAD or changes cached views.
func RunGitFsck(ctx context.Context, dir string, env []string, stdout, stderr io.Writer, args ...string) error {
	view, err := fsckGitView(ctx, dir)
	if err != nil {
		return err
	}
	defer os.RemoveAll(view.dir)
	if err := copyObservationIndex(ctx, view); err != nil {
		return err
	}
	cmd := TrustedGitCommand(ctx, dir, view.observationEnv(env), append([]string{"fsck", "--no-reflogs"}, args...)...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return cmd.Run()
}

func fsckGitView(ctx context.Context, workTree string) (*gitView, error) {
	return snapshotGitView(ctx, workTree, nil)
}

// Hook history and host-file review can supply a bounded, rooted copy
// of a linked config. The same allowlist applies before Git reads the view.
func snapshotGitView(ctx context.Context, workTree string, linkedConfig []byte) (*gitView, error) {
	return snapshotGitSource(ctx, workTree, linkedConfig, nil, false)
}

func snapshotGitSource(ctx context.Context, workTree string, linkedConfig []byte, module *moduleSnapshot, requireIdle bool) (_ *gitView, err error) {
	if err := validateIsolatedGitAccess(workTree); err != nil {
		return nil, err
	}
	gitDir, commonDir, err := resolveGitDirs(workTree, true, module.read)
	if err != nil {
		return nil, err
	}
	// Check the same store whose HEAD and refs we are about to copy.
	if requireIdle {
		if err := checkGitPublicationDir(gitDir); err != nil {
			return nil, err
		}
	}
	dir, err := GitScratchDir(workTree)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()
	common, err := safefile.OpenRoot(commonDir)
	if err != nil {
		return nil, err
	}
	defer common.Close()
	work, err := safefile.OpenRoot(gitDir)
	if err != nil {
		return nil, err
	}
	defer work.Close()
	if err := copyGitMetadataFile(ctx, work, "HEAD", filepath.Join(dir, "HEAD"), gitPointerLimit); err != nil {
		return nil, err
	}
	refs, err := safefile.OpenDir(common, "refs")
	if err != nil {
		return nil, err
	}
	defer refs.Close()
	if err := copyGitRefs(ctx, refs, filepath.Join(dir, "refs")); err != nil {
		return nil, err
	}
	// No user identity or remote can be imported through a link unless
	// the caller separately verified visibility in the checkout.
	structural := false
	if module != nil && gitDir == commonDir {
		module.store = gitDir
		linkedConfig, err = module.read(filepath.Join(gitDir, "config"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	if linkedConfig == nil && gitDir == commonDir && sameFile(commonDir, filepath.Join(workTree, ".git")) {
		mode, err := safefile.LstatMode(common, "config")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if mode&os.ModeSymlink != 0 {
			linkedConfig, err = readCheckoutInput(workTree, ".git/config", gitConfigLimit, nil)
			if err != nil {
				return nil, err
			}
			structural = true
		}
	}
	for _, file := range []struct {
		name  string
		limit int64
	}{{"packed-refs", gitStoreFileLimit}, {"shallow", gitStoreFileLimit}, {"config", gitConfigLimit}} {
		if file.name == "config" && linkedConfig != nil {
			if len(linkedConfig) > gitConfigLimit || gitDir != commonDir || module == nil && !sameFile(commonDir, filepath.Join(workTree, ".git")) {
				return nil, errors.New("invalid linked repository configuration")
			}
			continue
		}
		if err := copyGitMetadataFile(ctx, common, file.name, filepath.Join(dir, file.name), file.limit); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	source := linkedConfig
	if source == nil {
		source, err = readGitConfigSource(filepath.Join(dir, "config"))
		if err != nil {
			return nil, err
		}
	}
	records, err := gitConfigRecords(ctx, source)
	if err != nil {
		return nil, err
	}
	if structural {
		records = slices.DeleteFunc(records, func(record []byte) bool {
			key, _, _ := bytes.Cut(record, []byte{'\n'})
			switch strings.ToLower(string(key)) {
			case "core.repositoryformatversion", "extensions.objectformat", "extensions.refstorage", "extensions.worktreeconfig", "core.sparsecheckout", "core.sparsecheckoutcone", "index.sparse":
				return false
			}
			return true
		})
	}
	config, err := projectGitRecords(records)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "config"), config, 0o600); err != nil {
		return nil, err
	}
	if err := os.Symlink(filepath.Join(commonDir, "objects"), filepath.Join(dir, "objects")); err != nil {
		return nil, err
	}
	view := &gitView{workTree: workTree, gitDir: gitDir, commonDir: commonDir, dir: dir, hashBytes: indexHashBytes(records)}
	// Bind checkout reviews to sparse settings in this exact snapshot.
	// Keep them out of the commands that operate on the private index.
	for _, record := range records {
		key, _, _ := bytes.Cut(record, []byte{'\n'})
		switch strings.ToLower(string(key)) {
		case "extensions.worktreeconfig", "core.sparsecheckout", "core.sparsecheckoutcone", "index.sparse":
			view.sparseConfig = append(view.sparseConfig, record)
		}
	}
	return view, nil
}

// A config or info link may use another absolute link followed by "..".
// Re-anchor each absolute target at the pinned root, then interpret the
// remaining components in disk order. Never ask the kernel to follow a
// link, including if a parent changes while we are walking.
func readCheckoutInput(base, name string, limit int64, visible func(string) bool) ([]byte, error) {
	return readVisibleInput(base, name, limit, visible, visible)
}

func readVisibleInput(base, name string, limit int64, visible, linked func(string) bool) ([]byte, error) {
	root, err := safefile.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	dir := root
	defer func() {
		if dir != root {
			dir.Close()
		}
	}()
	invalid := errors.New("invalid linked Git input inside checkout")
	prefix := ""
	pending := strings.Split(name, "/")
	for hops := 0; len(pending) != 0; {
		part := pending[0]
		pending = pending[1:]
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if prefix == "" {
				return nil, invalid
			}
			prefix, _ = filepath.Split(prefix)
			prefix = strings.TrimSuffix(prefix, "/")
		} else {
			if visible != nil && !visible(filepath.Join(prefix, part)) {
				return nil, nil
			}
			mode, err := safefile.LstatMode(dir, part)
			if err != nil {
				return nil, err
			}
			switch {
			case mode&os.ModeSymlink != 0:
				if hops++; hops > 40 {
					return nil, invalid
				}
				visible = linked
				target, err := safefile.ReadLink(dir, part)
				if err != nil {
					return nil, err
				}
				if filepath.IsAbs(target) {
					canonical, err := filepath.EvalSymlinks(base)
					if err != nil {
						return nil, err
					}
					if target == canonical {
						target = "."
					} else if tail, ok := strings.CutPrefix(target, canonical+"/"); ok {
						target = tail
					} else {
						return nil, invalid
					}
					prefix = ""
				}
				pending = append(strings.Split(target, "/"), pending...)
			case mode.IsDir():
				prefix = filepath.Join(prefix, part)
			case mode.IsRegular() && len(pending) == 0:
				file, err := safefile.OpenRegular(dir, part)
				if err != nil {
					return nil, err
				}
				defer file.Close()
				info, err := file.Stat()
				if err != nil || hops > 0 && info.Sys().(*syscall.Stat_t).Nlink != 1 || info.Size() > limit {
					return nil, invalid
				}
				data, err := io.ReadAll(io.LimitReader(file, limit+1))
				if err != nil || int64(len(data)) != info.Size() {
					return nil, invalid
				}
				return data, nil
			default:
				return nil, invalid
			}
		}
		if dir != root {
			dir.Close()
		}
		dir = root
		if prefix != "" {
			child, err := safefile.OpenDir(root, prefix)
			if err != nil {
				return nil, err
			}
			dir = child
		}
	}
	return nil, invalid
}

func copyGitRefs(ctx context.Context, source *os.File, dest string) error {
	if err := os.Mkdir(dest, 0o700); err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := source.ReadDir(128)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		for _, entry := range entries {
			path := filepath.Join(dest, entry.Name())
			if entry.IsDir() {
				child, err := safefile.OpenDir(source, entry.Name())
				if err != nil {
					return err
				}
				err = copyGitRefs(ctx, child, path)
				closeErr := child.Close()
				if err := errors.Join(err, closeErr); err != nil {
					return err
				}
			} else if err := copyGitMetadataFile(ctx, source, entry.Name(), path, gitPointerLimit); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
	}
}

// copyGitMetadataFile copies one regular file below root, never following a link or waiting on a
// FIFO, and refuses one larger than limit: a box can truncate a file to a terabyte of holes.
func copyGitMetadataFile(ctx context.Context, root *os.File, name, dest string, limit int64) error {
	source, err := safefile.OpenRegular(root, name)
	if err != nil {
		return err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return err
	}
	if info.Size() > limit {
		return gitFileTooLarge(filepath.Join(root.Name(), name), info.Size(), limit)
	}
	target, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	copied, err := io.Copy(target, &gitMetadataReader{ctx: ctx, reader: io.LimitReader(source, limit+1)})
	if err == nil && copied > limit {
		err = gitFileTooLarge(filepath.Join(root.Name(), name), copied, limit)
	}
	// Git uses the index timestamp to decide which same-size files
	// still need a content comparison. A newer copy can hide a save.
	if err == nil && name == "index" {
		err = os.Chtimes(dest, info.ModTime(), info.ModTime())
	}
	return errors.Join(err, target.Close())
}

type gitMetadataReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r *gitMetadataReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}
