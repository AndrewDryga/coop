package forkspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// QualifyDefaultLFSStorage inspects only trusted native sources. Isolated clones
// use their own default cache; selecting arbitrary storage is not that contract.
// Native config is read as data, never through an alias, filter, helper or pager.
func QualifyDefaultLFSStorage(ctx context.Context, repository string) error {
	canonical, err := filepath.EvalSymlinks(repository)
	if err != nil {
		return err
	}
	roots, err := GitMetadataDirectories(canonical)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "--no-pager", "--git-dir="+roots[0], "--work-tree="+canonical,
		"config", "--includes", "--null", "--get", "lfs.storage")
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(key, "GIT_") || strings.HasPrefix(key, "GIT_CONFIG_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
	output, diagnostic := &lfsConfigOutput{}, &lfsConfigOutput{}
	cmd.Stdout, cmd.Stderr = output, diagnostic
	err = cmd.Run()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && output.Len() == 0 && diagnostic.Len() == 0 && ctx.Err() == nil {
		return nil
	}
	if err != nil || diagnostic.Len() != 0 || ctx.Err() != nil {
		return errors.Join(errors.New("cannot qualify native LFS storage configuration"), err, ctx.Err())
	}
	if data := output.Bytes(); len(data) == 0 || data[len(data)-1] != 0 || bytes.Count(data, []byte{0}) != 1 {
		return errors.New("native LFS storage configuration is malformed")
	}
	if output.Len() == 1 {
		return nil // An explicitly empty value selects Git LFS's default storage.
	}
	return fmt.Errorf("isolated forks require the default common-directory LFS cache; %s selects lfs.storage — existing work is unchanged", canonical)
}

// landedLFS is where a merge puts the Git LFS payloads it brings: storage inside root. elsewhere is
// the lfs.storage the project's Git LFS reads instead, when co:op does not write there.
type landedLFS struct {
	root               *os.Root
	storage, elsewhere string
}

func (s landedLFS) object(oid string) string { return lfsStoredObject(s.storage, oid) }

// openLandedLFS opens the storage repository's own Git LFS uses, so it finds the payloads a merge
// brings. A box can write the repository's config, so it must not choose where co:op writes: only
// an lfs.storage from the person's global config is followed, and one that leads anywhere the
// checkout holds is not. Any other custom storage leaves the payloads in the default place.
func openLandedLFS(ctx context.Context, repository string) (landedLFS, error) {
	store := landedLFS{storage: "lfs"}
	used, _, err := gitConfigContext(ctx, repository, "lfs.storage")
	if err != nil {
		return store, fmt.Errorf("read lfs.storage: %w", err)
	}
	trusted := used != "" && used == GlobalGitConfig("--get", "lfs.storage")
	switch {
	case trusted && filepath.IsAbs(used) && !within(used, repository):
		if err := os.MkdirAll(used, 0o700); err != nil {
			return store, err
		}
		store.storage = "."
		store.root, err = os.OpenRoot(used)
		return store, err
	case trusted && filepath.IsLocal(used): // Git LFS resolves it in the git dir
		store.storage = used
	case filepath.Clean(used) != "lfs":
		store.elsewhere = used
	}
	store.root, err = openLFSMetadata(repository)
	return store, err
}

// openLFSStores opens the default storage in the git dir of the project at repository and the one the
// person's Git LFS uses there when that is another.
func openLFSStores(ctx context.Context, repository string) ([]landedLFS, error) {
	stores, err := openDefaultLFSStore(repository)
	if err != nil {
		return nil, err
	}
	used, err := openLandedLFS(ctx, repository)
	if err != nil {
		closeLFSStores(stores)
		return nil, err
	}
	return append(stores, used), nil
}

func openDefaultLFSStore(repository string) ([]landedLFS, error) {
	root, err := openLFSMetadata(repository)
	if err != nil {
		return nil, err
	}
	return []landedLFS{{root: root, storage: "lfs"}}, nil
}

// givenLFSFolders is the folders of the stores that co:op gives a project's payloads from: the default one in
// its common Git folder, and an lfs.storage from the person's own config.
func givenLFSFolders(common string) []string {
	folders := []string{filepath.Join(common, "lfs")}
	if used := GlobalGitConfig("--get", "lfs.storage"); used != "" {
		if !filepath.IsAbs(used) {
			used = filepath.Join(common, used)
		}
		if used = filepath.Clean(used); used != folders[0] {
			folders = append(folders, used)
		}
	}
	return folders
}

// openForkLFSStores opens the storage inside the fork's own .git folder, and nothing outside it: an
// absolute lfs.storage in the person's config holds the payloads of every project, and a box can write
// a gitdir: or commondir there that names the project's.
func openForkLFSStores(fork string) ([]landedLFS, error) {
	checkout, err := os.OpenRoot(fork)
	if err != nil {
		return nil, err
	}
	defer checkout.Close()
	metadata, err := checkout.Lstat(".git")
	if err != nil {
		return nil, err
	}
	if !metadata.IsDir() {
		return nil, fmt.Errorf("%s is not a folder", filepath.Join(fork, ".git"))
	}
	storages := []string{"lfs"}
	if used := GlobalGitConfig("--get", "lfs.storage"); used != "" && filepath.IsLocal(used) && filepath.Clean(used) != "lfs" {
		storages = append(storages, used)
	}
	var stores []landedLFS
	for _, storage := range storages {
		root, err := checkout.OpenRoot(".git")
		if err != nil {
			closeLFSStores(stores)
			return nil, err
		}
		stores = append(stores, landedLFS{root: root, storage: storage})
		if opened, err := root.Stat("."); err != nil || !os.SameFile(metadata, opened) {
			closeLFSStores(stores)
			return nil, errors.Join(fmt.Errorf("%s changed while co:op opened it", filepath.Join(fork, ".git")), err)
		}
	}
	return stores, nil
}

func closeLFSStores(stores []landedLFS) {
	for _, store := range stores {
		_ = store.root.Close()
	}
}

// UsesLFS reports whether the person's own Git runs Git LFS in repository: its filter is in their
// config or in the project's. The value is only read, never run.
func UsesLFS(repository string) bool {
	clean, _, err := gitConfigContext(context.Background(), repository, "filter.lfs.clean")
	return err == nil && clean != ""
}

type lfsConfigOutput struct{ bytes.Buffer }

func (output *lfsConfigOutput) Write(data []byte) (int, error) {
	if output.Len()+len(data) > 4096 {
		return 0, errors.New("native LFS configuration output exceeds its bound")
	}
	return output.Buffer.Write(data)
}
