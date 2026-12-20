package box

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/fsfilter"
)

// filesystemVolumeProfile reports which other spellings of a name open the same file on root's
// volume: another letter case (Fold) or another Unicode form (Normalize). Both belong to the whole
// volume, so the test file goes in Coop's private folder when it shares root's device and nothing
// is written in the project. A root on another device gets both: a policy may then deny spellings
// the volume would not resolve, but never misses one it would.
func filesystemVolumeProfile(root, private string) (fsfilter.Profile, error) {
	rootInfo, err := os.Stat(root)
	if err != nil {
		return fsfilter.Profile{}, err
	}
	privateInfo, err := os.Stat(private)
	if err != nil {
		return fsfilter.Profile{}, err
	}
	rootID, rootOK := identityOf(rootInfo)
	privateID, privateOK := identityOf(privateInfo)
	if !rootOK || !privateOK {
		return fsfilter.Profile{}, errors.New("filesystem identity unavailable")
	}
	if rootID.dev != privateID.dev {
		return fsfilter.Profile{Fold: true, Normalize: true}, nil
	}
	name := filepath.Join(private, "Caf\u00e9")
	file, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fsfilter.Profile{}, err
	}
	defer os.Remove(name)
	base, err := file.Stat()
	if err := errors.Join(err, file.Close()); err != nil {
		return fsfilter.Profile{}, err
	}
	// Folding is tried on the ASCII letters alone and on the accented one, so a volume that folds
	// only one kind still counts as folding.
	var profile fsfilter.Profile
	for _, alias := range []struct {
		name       string
		equivalent *bool
	}{{"CAF\u00c9", &profile.Fold}, {"cAF\u00e9", &profile.Fold}, {"Cafe\u0301", &profile.Normalize}} {
		info, err := os.Stat(filepath.Join(private, alias.name))
		if err == nil {
			*alias.equivalent = *alias.equivalent || os.SameFile(base, info)
		} else if !os.IsNotExist(err) {
			return fsfilter.Profile{}, err
		}
	}
	fold, err := filesystemMayFold(private)
	if err != nil {
		return fsfilter.Profile{}, err
	}
	if fold {
		profile.Fold, profile.Normalize = true, true
	}
	return profile, nil
}

func nonoverlappingFilesystemRoots(roots []string) error {
	for i, root := range roots {
		for _, other := range roots[:i] {
			for _, pair := range [][2]string{{root, other}, {other, root}} {
				rel, err := filepath.Rel(pair[0], pair[1])
				if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					return errors.New("overlapping filesystem roots need one inherited policy")
				}
			}
		}
	}
	return nil
}
