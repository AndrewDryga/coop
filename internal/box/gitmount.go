package box

import (
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
)

// The checkout walk skips Git administration. Observe even absent names so
// creating them on the host invalidates a spare prepared without covers.
type gitLeaves struct {
	parent        fileIdentity
	config, hooks gitLeaf
}

type gitLeaf struct {
	id     fileIdentity
	mode   os.FileMode
	hidden bool
}

func checkoutGitLeaves(repo string) gitLeaves {
	var leaves gitLeaves
	parent := filepath.Join(repo, ".git")
	info, err := os.Lstat(parent)
	if err != nil || !info.IsDir() {
		return leaves
	}
	leaves.parent, _ = identityOf(info)
	read := func(name string, dir bool) gitLeaf {
		info, err := os.Lstat(filepath.Join(parent, name))
		if err != nil || dir && !info.IsDir() || !dir && !info.Mode().IsRegular() {
			return gitLeaf{}
		}
		id, _ := identityOf(info)
		return gitLeaf{id: id, mode: info.Mode(), hidden: !(gitConfigView{}).visible(repo, resolved{final: ".git/" + name})}
	}
	leaves.config = read("config", false)
	leaves.hooks = read("hooks", true)
	return leaves
}

func (a *mountAdmission) sameHooks() bool {
	if a.hookSeed == nil {
		return true
	}
	shadowed := NewShadowDecider(a.repo)
	sum := sha256.New()
	err := copyHookFolder(a.repo, ".git/hooks", "", func(name string) bool {
		hidden, err := shadowed(".git/hooks/" + name)
		return err != nil || hidden
	}, sum)
	var now [sha256.Size]byte
	if err == nil {
		copy(now[:], sum.Sum(nil))
	}
	return now == *a.hookSeed
}

// The launcher parses up to 1 MiB. Allow a larger raw snapshot for
// clients that read config directly, without feeding it to the parser.
const maxRawGitConfig = 16 << 20

// gitConfigMount pins the plain config the launcher read. Keep the raw
// host file separate from the private config with overrides and anchored
// include paths. Nothing from this snapshot is used to save settings.
type gitConfigMount struct {
	parent, file fileIdentity
	digest       [sha256.Size]byte
	mode         os.FileMode
}

func (c gitConfigMount) current(repo string) bool {
	if c == (gitConfigMount{}) {
		return true
	}
	var now gitConfigMount
	plain := ""
	_, _, err := (gitConfigView{}).readLimit(repo, &plain, &now, maxRawGitConfig)
	return err == nil && now == c
}

func (a *mountAdmission) coverConfig(view gitConfigView, settings *gitSettings, artifacts compositionArtifactOps) ([]Mount, string, error) {
	if settings != nil {
		if settings.plain == (gitConfigMount{}) {
			return nil, "", nil
		}
	} else if a.git.config.id == (fileIdentity{}) || a.git.config.hidden || view.covered(a.repo, resolved{final: ".git/config"}) {
		return nil, "", nil
	}
	// Even when we could not create the launcher's private store, a raw
	// client must not regain write access to the host file.
	var now gitConfigMount
	plain := ""
	data, _, err := view.readLimit(a.repo, &plain, &now, maxRawGitConfig)
	if err != nil {
		return nil, "", err
	}
	if settings != nil && now != settings.plain {
		return nil, "", errors.New("the checkout Git config changed during setup, retry")
	}
	if now == (gitConfigMount{}) {
		return nil, "", nil
	}
	source, err := artifacts.writeFile(artifacts.parent, string(data))
	if err != nil {
		return nil, "", err
	}
	if err := artifacts.chmod(source, now.mode|0400); err != nil {
		_ = os.Remove(source)
		return nil, "", err
	}
	targets, err := a.gitTargets(source, "config")
	if err != nil {
		_ = os.Remove(source)
		return nil, "", err
	}
	a.config = now
	var mounts []Mount
	for _, rel := range targets {
		mounts = append(mounts, Mount{Kind: Policy, Source: source, Target: a.workdir + "/" + rel, RO: true})
	}
	return mounts, source, nil
}

// A different parent spelling reaches the same entry on a folding disk.
// Cover both fixed components and budget the generated paths themselves.
func gitSpellings(file, name string) []string {
	if !foldsCase(file) {
		return []string{name}
	}
	others, _ := otherSpellings(name) // only .git, config and hooks
	return append([]string{name}, others...)
}

func (a *mountAdmission) gitTargets(source, leaf string) ([]string, error) {
	parent := filepath.Join(a.repo, ".git")
	names := gitSpellings(filepath.Join(parent, leaf), leaf)
	var targets []string
	for _, dir := range gitSpellings(parent, ".git") {
		for _, name := range names {
			rel := dir + "/" + name
			a.spellings.bytes += len(source) + len(a.workdir) + len(rel) + 10
			if a.spellings.bytes > maxCoverBytes {
				return nil, errors.New("the paths needed to protect Git settings exceed the mount argument limit. Use a shorter checkout path or kernel protection")
			}
			targets = append(targets, rel)
		}
	}
	return targets, nil
}
