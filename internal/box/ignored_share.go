package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/safefile"
)

// Individual shares are host decisions. A project file can neither add a
// path nor copy an approval into another checkout. The service anchor binds
// the file to the same checkout identity used for case-exposure approval.
func ignoredShareRecord(anchor string) (string, error) {
	root, err := serviceStateRoot("ignored-file-approvals")
	if err != nil {
		return "", err
	}
	return filepath.Join(root, anchor+".json"), nil
}

func readIgnoredShares(anchor string) ([]string, error) {
	file, err := ignoredShareRecord(anchor)
	if err != nil {
		return nil, err
	}
	dir, err := safefile.OpenRoot(filepath.Dir(file))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	data, err := safefile.ReadRegular(dir, filepath.Base(file), 8<<20)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var paths []string
	if json.Unmarshal(data, &paths) != nil || !slices.IsSorted(paths) || len(paths) > 256 || len(slices.Compact(paths)) != len(paths) || slices.ContainsFunc(paths, func(name string) bool { return !validIgnoredShare(name) }) {
		return nil, errors.New("invalid host record for shared hidden files")
	}
	return paths, nil
}

func validIgnoredShare(name string) bool {
	return validSharePath(name) && (strings.HasPrefix(name, ".") || strings.Contains(name, "/."))
}

// validSharePath is a path in the checkout that an approval may name.
func validSharePath(name string) bool {
	if name == "." || !fs.ValidPath(name) || len(name) > 4095 || !utf8.ValidString(name) || strings.ContainsAny(name, "*?[]\\") || strings.ContainsFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		switch strings.ToLower(part) {
		case ".git", ".claude", ".codex", ".coopignore", serviceApprovalMarker, networkstate.ProjectApprovalMarker:
			return false
		}
	}
	return true
}

// SharedHiddenFiles lists all exact approvals, including temporarily missing files.
func SharedHiddenFiles(repo string) []string {
	anchor, err := serviceApprovalAnchor(repo, false)
	if err != nil {
		return nil
	}
	paths, err := readIgnoredShares(anchor)
	if err != nil {
		return nil
	}
	return paths
}

func sharedIgnoredFiles(repo string) []string {
	return regularIgnoredFiles(repo, SharedHiddenFiles(repo))
}

func regularIgnoredFiles(repo string, paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	root, err := safefile.OpenRoot(repo)
	if err != nil {
		return nil
	}
	defer root.Close()
	// An old approval for a file never opens a whole directory or a link.
	return slices.DeleteFunc(paths, func(name string) bool {
		f, err := safefile.OpenRegular(root, name)
		if err != nil {
			return true
		}
		f.Close()
		return false
	})
}

func checkIgnoredShare(repo, name string) error {
	inventory, unreadable, err := inventoryAround(repo)
	if err != nil {
		return err
	}
	object, ok := inventory.objects[name]
	if !ok || !object.mode.IsRegular() {
		return errors.New("choose an existing regular file, with its exact name in this checkout")
	}
	profile := ignoredProfile(repo)
	hidden := NewShadowDecider(repo)
	flags := hostMetadata(repo, inventory, profile)
	for at := name; at != "."; at = path.Dir(at) {
		secret, err := hidden(at)
		if err != nil {
			return err
		}
		if secret || flags[at]&^fsfilter.Folder != 0 {
			return errors.New("this path is already protected and cannot be shared")
		}
	}
	ignored, err := ignoredHidden(repo, inventory, profile, nil)
	if err != nil {
		return err
	}
	if !ignored.private(name, false, profile) {
		return errors.New("choose a Git-ignored hidden file in this checkout")
	}
	if len(unreadable) != 0 {
		unlinked, err := unaccountedLinks(repo, inventory, nil)
		if err != nil {
			return err
		}
		if slices.Contains(unlinked, name) {
			return fmt.Errorf("%q has another hard link, which may be a hidden file in %q. co:op cannot read that folder", name, unreadable[0])
		}
	}
	return nil
}

// ReviewIgnoredFileShare checks eligibility before asking and binds the
// answer to the original checkout. A running box keeps its captured rules.
func ReviewIgnoredFileShare(ctx context.Context, repo, name string, share bool, confirm func() bool) error {
	if !validIgnoredShare(name) {
		return errors.New("choose one hidden file relative to this checkout, outside Git, Claude, Codex and .coopignore")
	}
	if share {
		if err := checkIgnoredShare(repo, name); err != nil {
			return err
		}
	}
	return changeFileApproval(ctx, repo, share, confirm, ignoredShareRecord, func(anchor, file string) error {
		paths, err := readIgnoredShares(anchor)
		if err != nil {
			return err
		}
		i, found := slices.BinarySearch(paths, name)
		if found == share {
			return nil
		}
		if share {
			if err := checkIgnoredShare(repo, name); err != nil {
				return err
			}
			if len(paths) >= 256 {
				return fmt.Errorf("this checkout already shares %d hidden files", len(paths))
			}
			paths = slices.Insert(paths, i, name)
		} else {
			paths = slices.Delete(paths, i, i+1)
		}
		return writePathList(file, paths)
	})
}

// changeFileApproval asks, then changes one host record of approved files under the checkout's lock.
// The answer belongs to the checkout the question named: another one at its path is refused. create
// gives a checkout without approvals its identity; without it there is nothing to withdraw.
func changeFileApproval(ctx context.Context, repo string, create bool, confirm func() bool, record func(anchor string) (string, error), change func(anchor, file string) error) error {
	before, err := os.Stat(repo)
	if err != nil {
		return err
	}
	anchor, err := serviceApprovalAnchor(repo, false)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !confirm() {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, os.ErrNotExist) {
		if !create {
			return nil
		}
		unlock, err := lockApprovalTransition(ctx, repo)
		if err != nil {
			return err
		}
		defer unlock()
		if after, e := os.Stat(repo); e != nil || !os.SameFile(before, after) {
			return errors.New("the checkout changed, run coop approve again")
		}
		anchor, err = serviceApprovalAnchor(repo, true)
		if err != nil {
			return err
		}
	}
	file, err := record(anchor)
	if err != nil {
		return err
	}
	if err := networkstate.CheckPathExposure(filepath.Dir(file), []string{repo}); err != nil {
		return err
	}
	return withHiddenFilesLock(ctx, repo, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		actual, err := serviceApprovalAnchor(repo, false)
		after, statErr := os.Stat(repo)
		if err != nil || actual != anchor || statErr != nil || !os.SameFile(before, after) {
			return errors.New("the checkout changed, run coop approve again")
		}
		return change(anchor, file)
	})
}
