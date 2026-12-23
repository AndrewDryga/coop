package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
)

// PrivateFolderReview tracks what a checkout's boxes have kept private. Adding a
// cover needs no permission. Removing one would share the computer's copy again.
type PrivateFolderReview struct {
	repo                        string
	Previous, Requested, Shared []string
}

func privateFolderRecord(repo string) (string, error) {
	dir, err := serviceStateRoot("private-folders")
	if err != nil {
		return "", err
	}
	if err := networkstate.CheckPathExposure(dir, []string{repo}); err != nil {
		return "", err
	}
	return filepath.Join(dir, hiddenFilesName(repo)), nil
}

func readPrivateFolders(repo string) ([]string, error) {
	file, err := privateFolderRecord(repo)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, ok := readBounded(f, 128<<10) // 16 paths of 1024 bytes, including JSON escaping
	var paths []string
	if !ok || json.Unmarshal(data, &paths) != nil || paths == nil || !slices.IsSorted(paths) ||
		!validPrivateRecord(paths) {
		return nil, fmt.Errorf("cannot read the private folders recorded for %s", repo)
	}
	return paths, nil
}

// covers uses exact spelling. On a case-sensitive disk two case variants can be
// different directories, and a change to a narrower path exposes its siblings.
func covers(paths []string, folder string) bool {
	return slices.ContainsFunc(paths, func(p string) bool { return folder == p || strings.HasPrefix(folder, p+"/") })
}

// ReviewPrivateFolders compares the requested list with the covers this checkout uses.
func ReviewPrivateFolders(repo string, folders []string) (PrivateFolderReview, error) {
	canonical, err := canonicalProjectDir(repo)
	if err != nil {
		return PrivateFolderReview{}, err
	}
	r := PrivateFolderReview{repo: canonical, Requested: slices.Clone(folders)}
	if err := project.NormalizePrivate(r.Requested); err != nil {
		return r, err
	}
	slices.Sort(r.Requested)
	previous, err := readPrivateFolders(r.repo)
	if err != nil {
		return r, err
	}
	r.Previous = previous
	for _, old := range previous {
		if !covers(r.Requested, old) {
			r.Shared = append(r.Shared, old)
		}
	}
	return r, nil
}

// Keep the old cover when a new one is narrower. Disjoint additions can
// start immediately, even while a removal waits for review.
func (r PrivateFolderReview) effective() []string {
	folders := slices.Clone(r.Shared)
	for _, folder := range r.Requested {
		if !covers(r.Shared, folder) {
			folders = append(folders, folder)
		}
	}
	slices.Sort(folders)
	return folders
}

func (r PrivateFolderReview) save(ctx context.Context, folders []string) error {
	file, err := privateFolderRecord(r.repo)
	if err != nil {
		return err
	}
	// Serialize a launch adding protection and a person approving a removal.
	// Both must still see the exact baseline they started from.
	return withHiddenFilesLock(ctx, r.repo, func() error {
		current, err := readPrivateFolders(r.repo)
		if err != nil {
			return err
		}
		if slices.Equal(current, folders) {
			return nil
		}
		if !slices.Equal(current, r.Previous) {
			return errors.New("the checkout's private folders changed, try again")
		}
		return writePrivateFolders(file, folders)
	})
}

func writePrivateFolders(file string, folders []string) error {
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		return err
	}
	data, err := json.Marshal(append([]string{}, folders...))
	if err != nil {
		return err
	}
	return config.WriteFileAtomicMode(file, append(data, '\n'), 0600)
}

// Approve saves just the paths shown. Further edits are compared on the next launch.
func (r PrivateFolderReview) Approve(ctx context.Context) error {
	p, err := project.Load(r.repo)
	if err != nil {
		return err
	}
	paths := slices.Clone(p.Box.Private)
	slices.Sort(paths)
	if !slices.Equal(paths, r.Requested) {
		return errors.New("box.private changed, run coop approve again")
	}
	return r.save(ctx, paths)
}

// The on-disk list must already be normalized. Never repair a damaged record
// by silently mounting another directory.
func validPrivateRecord(paths []string) bool {
	clean := slices.Clone(paths)
	return project.NormalizePrivate(clean) == nil && slices.Equal(paths, clean)
}

// PrivateFolderApprovalFile lets status refresh its review after an answer.
func PrivateFolderApprovalFile(repo string) string {
	file, _ := privateFolderRecord(canonicalWorkspace(repo))
	return file
}

// HasPrivateFolderRecord includes an approved empty list. A fork may still
// have volumes to clean up after its last folder was removed from project.yaml.
func HasPrivateFolderRecord(repo string) bool {
	file, err := privateFolderRecord(canonicalWorkspace(repo))
	if err != nil {
		return true
	}
	_, err = os.Lstat(file)
	return !errors.Is(err, os.ErrNotExist)
}

// RetirePrivateFolders removes the covers only once the checkout is gone.
// Pass the canonical checkout path captured before removal.
func RetirePrivateFolders(repo string) error {
	file, err := privateFolderRecord(repo)
	if err != nil {
		return err
	}
	if err = os.Remove(file); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func snapshotPrivateFolders(parent, fork string) error {
	paths, err := readPrivateFolders(parent)
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		return RetirePrivateFolders(fork)
	}
	file, err := privateFolderRecord(fork)
	if err != nil {
		return err
	}
	return writePrivateFolders(file, paths)
}
