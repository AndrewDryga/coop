package box

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/safefile"
	"github.com/AndrewDryga/coop/internal/shellword"
	"golang.org/x/sys/unix"
)

// The kernel rules keep a box from writing the project's .git/config, because host Git runs what
// that file names (filesystem_snapshot.go, gitMetadata). Git keeps a repository's saved settings
// nowhere else, so `git config`, `git remote add`, `git branch -u` and `git push -u` could no
// longer save anything in a box.
//
// So every box that can write the checkout gets a private common Git folder, built new by the host
// for that one launch and removed when the box ends. It holds a config file of the box's own (the
// project's config as it is at launch, with the saved settings applied) and a link to every other
// entry of the project's .git. A `git` launcher makes Git use it for the project's repository.
//
// Nothing a box writes there is used again as it is. When the box ends, the host reads the box's
// config and saves the settings on a short list of keys that hold data and name no command
// (savableGitKey). They are kept in co:op's state on the host, which no box mounts, and applied
// to the config of the next box. The project's .git/config is never written.
//
// This is convenience only. The kernel rules are the boundary and none of this is needed for it:
// a program that runs the real Git directly sees the project's config, read-only, as before.

const (
	// GitSettingsPath is where a box's private Git folder is mounted. The path is fixed, so what
	// Git records with it reads the same in every box.
	GitSettingsPath = "/coop/git"
	// gitSettingsCommon is the common Git folder in it. It is named .git because `git worktree
	// list` prints this folder's parent as the main worktree.
	gitSettingsCommon = GitSettingsPath + "/.git"
	// gitSettingsExec is the folder the launcher fills with links to Git's own programs, with
	// itself as `git`, and gives Git as its exec path. Git puts that folder first on PATH for
	// everything it starts, so a hook's or an alias's `git` is the launcher too.
	gitSettingsExec = GitSettingsPath + "/exec"
	// GitLauncherPath is where the git launcher is mounted: in the folder that leads PATH in every
	// co:op image, so `git` finds it before the real Git.
	GitLauncherPath = agents.LauncherDir + "/git"

	// maxGitConfig bounds a config file a launch or a harvest reads. A larger one is not read.
	maxGitConfig = 1 << 20

	gitSettingsVersion = 1

	// maxSavedGitKeys and maxSavedGitBytes bound the record of saved settings: its keys, and the
	// bytes of every key with its values and the project's values recorded beside them. A box
	// chooses how many keys it writes, and without a bound a later launch pays for each one.
	maxSavedGitKeys  = 256
	maxSavedGitBytes = 64 << 10
)

// gitSettingsLinks are linked even when the project's .git lacks them, so what Git creates there
// later lands in the project and not in the private folder. HEAD is here because `git worktree
// list` reads it from the common folder for the main worktree. Git makes rr-cache through a link
// to nothing by itself. The launcher makes worktrees and lfs in the project when a command needs
// them. A launch itself changes nothing in the project's .git.
var gitSettingsLinks = []string{"HEAD", "objects", "refs", "packed-refs", "logs", "info", "hooks", "shallow", "remotes", "branches", "worktrees", "modules", "lfs", "rr-cache"}

// gitSettings is one box's private Git folder.
type gitSettings struct {
	root, repo string
	id         string
	dir        string // the folder the box mounts at GitSettingsPath
	lock       *os.File
	start      gitSettingsStart
	view       gitConfigView
	plain      gitConfigMount
}

// The box may start with earlier box settings overlaid on the host config.
// Keep the host values of those keys alongside the exact config the box saw.
// Both stay outside the mount so interrupted launches make the same comparison.
type gitSettingsStart struct {
	legacy  bool
	Source  string          `json:"source,omitempty"`
	Initial []byte          `json:"initial"`
	Bases   gitConfigValues `json:"bases,omitempty"`
}

func readGitSettingsStart(path string) (gitSettingsStart, bool) {
	// The config is base64 in JSON. The overrides come from the bounded saved record.
	data, ok := readRegularFile(path, 3*maxGitConfig)
	if !ok {
		return gitSettingsStart{}, false
	}
	if !bytes.HasPrefix(data, []byte("{")) {
		// Older launches saved just the config given to the box. Only carry a
		// change forward if the host still agrees with that starting value.
		return gitSettingsStart{Initial: data, legacy: true}, len(data) <= maxGitConfig
	}
	var start gitSettingsStart
	if json.Unmarshal(data, &start) != nil || start.Initial == nil || len(start.Initial) > maxGitConfig || len(start.Bases) > maxSavedGitKeys {
		return gitSettingsStart{}, false
	}
	return start, true
}

// gitSettingsRoot is the host folder that holds repo's saved Git settings and the private folders
// of its running boxes, keyed by the checkout's real path as hiddenFilesKey keys one.
func gitSettingsRoot(repo string) (string, error) {
	root, err := serviceStateRoot("git-settings")
	if err != nil {
		return "", err
	}
	canonical, err := filepath.EvalSymlinks(repo)
	if err != nil {
		if canonical, err = filepath.Abs(repo); err != nil {
			return "", err
		}
	}
	sum := sha256.Sum256([]byte(canonical))
	return filepath.Join(root, hex.EncodeToString(sum[:])), nil
}

// gitConfigView is the launch's view of a linked config. A file hidden
// behind another mount must not reappear through the private Git folder.
type gitConfigView struct {
	workdir  string
	snapshot *filesystemSnapshot
	mounts   []Mount
	hooks    []hookFolderCopy
}

func (v gitConfigView) covered(repo string, at resolved) bool {
	key := hostsurface.Key
	// A separate .GIT on a case-sensitive disk does not cover .git.
	if v.snapshot == nil && len(at.links) == 0 && (at.final == ".git/config" || at.final == ".git/hooks") && !foldsCase(filepath.Join(repo, ".git")) {
		key = func(name string) string { return name }
	}
	covered := map[string]bool{}
	for _, m := range v.mounts {
		if rel, ok := strings.CutPrefix(m.Target, v.workdir+"/"); ok {
			covered[key(rel)] = true
		}
	}
	for _, folder := range v.hooks {
		covered[key(folder.rel)] = true
	}
	if v.snapshot != nil {
		for rel := range v.snapshot.secretPaths() {
			covered[key(rel)] = true
		}
	}
	for _, name := range append(slices.Clone(at.links), at.final) {
		for rel := name; rel != "."; rel = path.Dir(rel) {
			if covered[key(rel)] {
				return true
			}
		}
	}
	return false
}

func (v gitConfigView) visible(repo string, at resolved) bool {
	if v.covered(repo, at) {
		return false
	}
	if v.snapshot == nil {
		shadowed := NewShadowDecider(repo)
		for _, name := range append(slices.Clone(at.links), at.final) {
			for rel := name; rel != "."; rel = path.Dir(rel) {
				if hidden, err := shadowed(rel); err != nil || hidden {
					return false
				}
			}
		}
	}
	return true
}

// A plain config keeps its old empty source key. For a link, bind the
// launch and saved values to the route, not the inode. An editor can
// atomically replace a config without losing unrelated local settings.
func (v gitConfigView) read(repo string, expected *string, plain *gitConfigMount) ([]byte, string, error) {
	return v.readLimit(repo, expected, plain, maxGitConfig)
}

func (v gitConfigView) readLimit(repo string, expected *string, plain *gitConfigMount, limit int64) ([]byte, string, error) {
	invalid := fmt.Errorf("the project's .git/config must be a visible regular file of at most %d MiB inside the checkout", limit>>20)
	root, err := safefile.OpenRoot(repo)
	if err != nil {
		return nil, "", err
	}
	defer root.Close()
	tree := hostFileTree{root: repo}
	at := tree.resolve(".git/config")
	if !at.ok || len(at.missing) != 0 {
		return nil, "", invalid
	}
	source := ""
	if !v.visible(repo, at) {
		return nil, "", invalid
	}
	if len(at.links) != 0 {
		chain, err := hostLinkChain(root, at.links)
		if err != nil {
			return nil, "", invalid
		}
		sum := sha256.Sum256([]byte(chain + at.final))
		source = hex.EncodeToString(sum[:])
	}
	if expected != nil && *expected != source {
		return nil, "", errors.New("the project's Git settings link changed")
	}
	file, err := safefile.OpenRegular(root, filepath.FromSlash(at.final))
	if err != nil {
		return nil, "", invalid
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, "", invalid
	}
	id, ok := identityOf(info)
	if !ok || v.snapshot != nil && v.snapshot.protected[id]&fsfilter.Secret != 0 {
		return nil, "", invalid
	}
	if len(at.links) > 0 && info.Sys().(*syscall.Stat_t).Nlink > 1 {
		return nil, "", invalid
	}
	data, ok := readBounded(file, limit)
	if !ok {
		return nil, "", invalid
	}
	if plain != nil && source == "" && info.Sys().(*syscall.Stat_t).Nlink == 1 {
		parent, err := os.Lstat(filepath.Join(repo, ".git"))
		if err != nil || !parent.IsDir() {
			return nil, "", invalid
		}
		dir, ok := identityOf(parent)
		if !ok {
			return nil, "", invalid
		}
		*plain = gitConfigMount{parent: dir, file: id, digest: sha256.Sum256(data), mode: info.Mode().Perm() & 0444}
	}
	return data, source, nil
}

// prepareGitSettings builds a new private Git folder for one box of repo, or returns nil when the
// project's .git is not a real folder (a linked worktree, a submodule, or no repository): the box
// then cannot reach that repository's Git folder at all. workdir is the project's path in the box.
// The caller closes what it gets once the box has ended. mounted lists the host folders that
// containers of co:op boxes bind now; it is asked only when a folder was left behind.
func prepareGitSettings(repo string, view gitConfigView, mounted func() ([]string, error)) (*gitSettings, error) {
	gitDir := filepath.Join(repo, ".git")
	if info, err := os.Lstat(gitDir); err != nil || !info.IsDir() {
		return nil, nil
	}
	var plain gitConfigMount
	hostConfig, source, err := view.read(repo, nil, &plain)
	if err != nil {
		return nil, err
	}
	root, err := gitSettingsRoot(repo)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(root, "boxes"), 0o700); err != nil {
		return nil, err
	}
	// A filtered launch names its mounts by their real paths.
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return nil, err
	}
	reapGitSettings(root, repo, view, mounted)
	removeStaleGitSettingsFiles(root)
	s, err := newGitSettingsBox(root, repo)
	if err != nil {
		return nil, err
	}
	s.view, s.start.Source, s.plain = view, source, plain
	if err := s.build(hostConfig, gitDir, view.workdir+"/.git"); err != nil {
		s.remove()
		return nil, err
	}
	return s, nil
}

// newGitSettingsBox takes a new box name by its lock. The lock is held for as long as the box
// runs, so a later launch can tell a folder a dead launch left from one in use.
func newGitSettingsBox(root, repo string) (*gitSettings, error) {
	for range 8 {
		id := strings.ToLower(rand.Text())
		lock, err := os.OpenFile(filepath.Join(root, "boxes", id+".lock"), os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			return nil, err
		}
		// A launch that is clearing leftovers may have taken the new lock for a moment, or removed
		// it: then this name is spent and another is taken.
		info, err := lock.Stat()
		if err == nil && unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil {
			if linked, err := os.Lstat(lock.Name()); err == nil && os.SameFile(info, linked) {
				return &gitSettings{root: root, repo: repo, id: id, dir: filepath.Join(root, "boxes", id), lock: lock}, nil
			}
		}
		lock.Close()
	}
	return nil, errors.New("could not take a name for the box's Git folder")
}

func (s *gitSettings) build(hostConfig []byte, gitDir, boxGit string) error {
	common := filepath.Join(s.dir, filepath.Base(gitSettingsCommon))
	programs := filepath.Join(s.dir, filepath.Base(gitSettingsExec))
	for _, dir := range []string{s.dir, common, programs} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			return err
		}
	}
	if err := os.Symlink(GitLauncherPath, filepath.Join(programs, "git")); err != nil {
		return err
	}
	config := filepath.Join(common, "config")
	if err := os.WriteFile(config, hostConfig, 0o644); err != nil {
		return err
	}
	if err := anchorGitIncludes(config, hostConfig, boxGit); err != nil {
		return err
	}
	if err := s.applySavedGitSettings(config, hostConfig); err != nil {
		return err
	}
	initial, ok := readRegularFile(config, maxGitConfig)
	if !ok {
		return errors.New("the box's Git config could not be read back")
	}
	s.start.Initial = initial
	data, err := json.Marshal(s.start)
	if err != nil {
		return err
	}
	// Kept beside the folder, out of the box's reach, for the launch that finds this one left over.
	if err := os.WriteFile(filepath.Join(s.root, "boxes", s.id+".initial"), data, 0o600); err != nil {
		return err
	}
	return linkGitSettings(common, gitDir, boxGit)
}

// close saves what the box changed and removes its folder.
func (s *gitSettings) close() {
	if s == nil {
		return
	}
	harvestGitSettings(s.root, s.repo, s.dir, s.start, s.view)
	s.remove()
}

func (s *gitSettings) remove() {
	removeGitSettingsBox(s.root, s.id)
	s.lock.Close()
}

// removeGitSettingsBox removes a box's folder, then its lock. The caller holds the lock.
func removeGitSettingsBox(root, id string) {
	base := filepath.Join(root, "boxes", id)
	removeBoxFolder(base)
	_ = os.Remove(base + ".initial")
	if _, err := os.Lstat(base); errors.Is(err, os.ErrNotExist) {
		_ = os.Remove(base + ".lock")
	}
}

// removeBoxFolder removes a folder a box could write. A box can leave a folder with no
// permissions, which nothing below it can be removed from, so the walk first gives each folder
// its owner's permissions back. It follows no link.
func removeBoxFolder(base string) {
	_ = filepath.WalkDir(base, func(path string, entry os.DirEntry, _ error) error {
		if entry != nil && entry.IsDir() {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
	_ = os.RemoveAll(base)
}

// reapGitSettings saves from and removes the folders of boxes that ended without their launch
// closing them (the launch was killed, or the machine went down). A launch that was killed can
// leave its container running, and that box still uses its folder. So a folder is removed only
// when the runtime's list of mounted folders was read and does not hold it. Whatever it cannot
// read or remove stays for a later launch and never stops this one.
func reapGitSettings(root, repo string, view gitConfigView, mounted func() ([]string, error)) {
	entries, err := os.ReadDir(filepath.Join(root, "boxes"))
	if err != nil {
		return
	}
	var sources []string
	asked, known := false, false
	inUse := func(id string) bool {
		if !asked {
			asked = true
			if mounted != nil {
				var err error
				sources, err = mounted()
				known = err == nil
			}
		}
		// The runtime may spell the path another way, and the random name is enough to tell.
		return !known || slices.ContainsFunc(sources, func(source string) bool {
			return filepath.Base(source) == id || strings.Contains(source, "/boxes/"+id+"/")
		})
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".lock")
		if !ok {
			continue
		}
		path := filepath.Join(root, "boxes", entry.Name())
		lock, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			continue
		}
		// A lock that is held belongs to a launch that runs.
		info, err := lock.Stat()
		if err == nil && info.Mode().IsRegular() && unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil {
			if linked, err := os.Lstat(path); err == nil && os.SameFile(info, linked) && !inUse(id) {
				dir := filepath.Join(root, "boxes", id)
				if start, ok := readGitSettingsStart(dir + ".initial"); ok {
					harvestGitSettings(root, repo, dir, start, view)
				}
				removeGitSettingsBox(root, id)
			}
		}
		lock.Close()
	}
}

// gitSettingsMounted lists the host folders that the containers of co:op boxes bind, running or
// not, for reapGitSettings.
func gitSettingsMounted(ctx context.Context, rt runtime.Runtime) func() ([]string, error) {
	return func() ([]string, error) {
		if ctx == nil {
			ctx = context.Background()
		}
		binds, err := rt.BindMountsByLabels(ctx, map[string]string{LabelKey: LabelBox}, true, true)
		if err != nil {
			return nil, err
		}
		sources := make([]string, 0, len(binds))
		for _, bind := range binds {
			sources = append(sources, bind.Source)
		}
		return sources, nil
	}
}

// removeStaleGitSettingsFiles removes the temporary files a killed launch left in root. A file
// younger than an hour may belong to a launch that runs.
func removeStaleGitSettingsFiles(root string) {
	for _, pattern := range []string{"read-*.config", "saved-*.json"} {
		names, _ := filepath.Glob(filepath.Join(root, pattern))
		for _, name := range names {
			if info, err := os.Lstat(name); err == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) > time.Hour {
				_ = os.Remove(name)
			}
		}
	}
}

// readRegularFile reads a regular file of at most limit bytes without following a link at its
// name. The box can write its private folder, and the project's .git where the kernel rules are
// off, and could leave a link, a pipe or a huge file there.
func readRegularFile(path string, limit int64) ([]byte, bool) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	defer file.Close()
	return readBounded(file, limit)
}

func readBounded(file *os.File, limit int64) ([]byte, bool) {
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, false
	}
	return data, true
}

// readBoxGitConfig reads the config a box left in its private folder. The box owned every name
// below the folder, so the path is opened inside it and a link that leads out is refused.
func readBoxGitConfig(dir string) ([]byte, bool) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, false
	}
	defer root.Close()
	file, err := root.OpenFile(filepath.Join(filepath.Base(gitSettingsCommon), "config"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	defer file.Close()
	return readBounded(file, maxGitConfig)
}

// gitConfigValues is what `git config --list` reports for one file: each key's values in order.
// Git lower-cases the section and the variable name and keeps the subsection as written.
type gitConfigValues map[string][]string

// listGitConfig reads a config file with the host's Git. path is a file the host wrote.
func listGitConfig(path string) (gitConfigValues, error) {
	out, err := forkspace.ConfigFile(path, "--list", "-z")
	if err != nil {
		return nil, err
	}
	values := gitConfigValues{}
	for _, entry := range bytes.Split(out, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		// A key with no value at all is a true boolean, which Git prints without the newline.
		key, value, found := strings.Cut(string(entry), "\n")
		if !found {
			value = "true"
		}
		values[key] = append(values[key], value)
	}
	return values, nil
}

// listGitConfigBytes is listGitConfig for bytes read from a file the host does not own: Git reads
// a copy in co:op's state, never the box's file itself.
func listGitConfigBytes(root string, data []byte) (gitConfigValues, error) {
	file, err := os.CreateTemp(root, "read-*.config")
	if err != nil {
		return nil, err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	return listGitConfig(file.Name())
}

// anchorGitIncludes makes the relative include paths in the box's copy of the project's config
// absolute. Git reads a relative one from the folder of the file that names it, which for the copy
// is the private folder.
func anchorGitIncludes(config string, data []byte, boxGit string) error {
	if !bytes.Contains(bytes.ToLower(data), []byte("[include")) {
		return nil
	}
	values, err := listGitConfig(config)
	if err != nil {
		return err
	}
	for _, key := range slices.Sorted(mapKeys(values)) {
		if key != "include.path" && !(strings.HasPrefix(key, "includeif.") && strings.HasSuffix(key, ".path")) {
			continue
		}
		for _, path := range values[key] {
			if path == "" || strings.HasPrefix(path, "/") || strings.HasPrefix(path, "~") {
				continue
			}
			// Replaced where it stands: an include reads its file at that point, so its place
			// among the other settings decides which value wins.
			if _, err := forkspace.ConfigFile(config, "--fixed-value", "--replace-all", key, boxGit+"/"+path, path); err != nil {
				return fmt.Errorf("git config --replace-all %s: %w", key, err)
			}
		}
	}
	return nil
}

func mapKeys[V any](values map[string]V) func(yield func(string) bool) {
	return func(yield func(string) bool) {
		for key := range values {
			if !yield(key) {
				return
			}
		}
	}
}

// savableGitKey reports whether a box's value for key is saved for later boxes. Every key here
// holds data only: Git never runs a value of one as a command. Left out on purpose are the keys
// beside them that do name a program (remote.<name>.uploadpack, receivepack, vcs and proxy,
// submodule.<name>.update, which takes "!command"), every core.* key, and every other section.
// The sparse-checkout keys are left out too: under the kernel rules the command cannot write its
// patterns (.git/info/sparse-checkout) or .git/config.worktree, so the keys alone would be saved.
func savableGitKey(key string) bool {
	first, last := strings.IndexByte(key, '.'), strings.LastIndexByte(key, '.')
	if first <= 0 || strings.ContainsFunc(key, isControl) {
		return false
	}
	section, name, named := key[:first], key[last+1:], first != last
	switch section {
	case "remote":
		return named && slices.Contains([]string{"url", "pushurl", "fetch", "push", "tagopt"}, name)
	case "branch":
		return named && slices.Contains([]string{"remote", "merge", "rebase"}, name)
	case "submodule":
		return named && slices.Contains([]string{"url", "active"}, name)
	case "user":
		return !named && (name == "name" || name == "email")
	}
	return false
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f }

// savableGitValues reports whether values may be saved for key. A value with a control byte is
// not. Where Git reads the value as an address (a remote's URLs, a submodule's URL, and a branch's
// remote, which may be a URL), one that starts with "ext::" names a command to run as the
// transport, and one that starts with "-" could be read as an option, so neither is saved.
func savableGitValues(key string, values []string) bool {
	name := key[strings.LastIndexByte(key, '.')+1:]
	address := name == "url" || name == "pushurl" || strings.HasPrefix(key, "branch.") && name == "remote"
	for _, value := range values {
		if strings.ContainsFunc(value, isControl) {
			return false
		}
		if address && (strings.HasPrefix(value, "ext::") || strings.HasPrefix(value, "-")) {
			return false
		}
	}
	return true
}

// savedGitSetting is one saved key: the values a box left for it, and the values the project's
// own config had for it then. No values means the box removed the key. When the project's values
// are no longer those, a person changed the setting on the host since, and the host's wins.
type savedGitSetting struct {
	Source string   `json:"source,omitempty"`
	Values []string `json:"values"`
	Base   []string `json:"base"`
}

// savedGitSettings is the host's record of what boxes of one checkout saved.
type savedGitSettings struct {
	Version int `json:"version"`
	// Repo is the checkout's path, for a later sweep of checkouts that are gone.
	Repo     string                     `json:"repo"`
	Settings map[string]savedGitSetting `json:"settings"`
}

func savedGitSettingsPath(root string) string { return filepath.Join(root, "saved.json") }

// savedGitSettingsFit reports whether a record is within the bounds.
func savedGitSettingsFit(saved map[string]savedGitSetting) bool {
	size := 0
	for key, setting := range saved {
		size += len(key) + len(setting.Source)
		for _, value := range setting.Values {
			size += len(value)
		}
		for _, value := range setting.Base {
			size += len(value)
		}
	}
	return len(saved) <= maxSavedGitKeys && size <= maxSavedGitBytes
}

// loadSavedGitSettings reads the record. One that is missing, unreadable, of another version or
// over the bounds holds nothing.
func loadSavedGitSettings(root string) map[string]savedGitSetting {
	data, ok := readRegularFile(savedGitSettingsPath(root), maxGitConfig)
	var record savedGitSettings
	if !ok || json.Unmarshal(data, &record) != nil || record.Version != gitSettingsVersion || !savedGitSettingsFit(record.Settings) {
		return nil
	}
	return record.Settings
}

// applySavedGitSettings writes the saved settings into a box's new config. Each key and value is
// checked again, so the record is trusted for no more than a box is. A key whose values in the
// project's config are no longer the ones recorded with it is dropped from the record instead.
//
// The cost does not grow with the record: Git lists the project's config once, removes each
// saved key the project's config has (those are bounded by that file, which no box writes), and
// lists the result once. The new values are written in one go as text co:op quotes itself, and
// that last listing must show exactly the values meant, or the box gets the project's config
// with nothing applied.
func (s *gitSettings) applySavedGitSettings(config string, hostConfig []byte) error {
	root, repo := s.root, s.repo
	saved := loadSavedGitSettings(root)
	if len(saved) == 0 {
		return nil
	}
	plain, err := os.ReadFile(config)
	if err != nil {
		return err
	}
	// The project's own values, with no include path rewritten: what the record was saved against.
	host, err := listGitConfigBytes(root, hostConfig)
	if err != nil {
		return err
	}
	want, err := listGitConfig(config)
	if err != nil {
		return err
	}
	var stale []string
	bases := gitConfigValues{}
	var added strings.Builder
	for _, key := range slices.Sorted(mapKeys(saved)) {
		setting := saved[key]
		if !savableGitKey(key) || !savableGitValues(key, setting.Values) {
			continue
		}
		if s.start.Source != setting.Source || !slices.Equal(host[key], setting.Base) {
			stale = append(stale, key)
			continue
		}
		bases[key] = host[key]
		if len(want[key]) > 0 {
			if _, err := forkspace.ConfigFile(config, "--unset-all", key); err != nil {
				return fmt.Errorf("git config --unset-all %s: %w", key, err)
			}
		}
		delete(want, key)
		if len(setting.Values) > 0 {
			want[key] = setting.Values
			writeGitSetting(&added, key, setting.Values)
		}
	}
	if added.Len() > 0 {
		file, err := os.OpenFile(config, os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		_, err = file.WriteString("\n" + added.String())
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	if got, err := listGitConfig(config); err != nil || !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		return os.WriteFile(config, plain, 0o644)
	}
	s.start.Bases = bases
	if len(stale) > 0 {
		_ = updateSavedGitSettings(root, repo, func(record map[string]savedGitSetting) bool {
			before := len(record)
			for _, key := range stale {
				if record[key].Source == saved[key].Source && slices.Equal(record[key].Base, saved[key].Base) && slices.Equal(record[key].Values, saved[key].Values) {
					delete(record, key)
				}
			}
			return len(record) != before
		})
	}
	return nil
}

// writeGitSetting writes one savable key's values as config text. The section and the variable
// are from savableGitKey's fixed lists. The name between them and each value are quoted, with
// Git's two escapes, and savableGitKey and savableGitValues let no control byte through.
func writeGitSetting(text *strings.Builder, key string, values []string) {
	quote := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace
	first, last := strings.IndexByte(key, '.'), strings.LastIndexByte(key, '.')
	if first == last {
		fmt.Fprintf(text, "[%s]\n", key[:first])
	} else {
		fmt.Fprintf(text, "[%s \"%s\"]\n", key[:first], quote(key[first+1:last]))
	}
	for _, value := range values {
		fmt.Fprintf(text, "\t%s = \"%s\"\n", key[last+1:], quote(value))
	}
}

// harvestGitSettings saves what a box changed. It compares the config the box left with the one
// the launch gave it. For each savable key whose values the box changed, it records the box's
// values only if the host still has its launch value. Returning to that value clears the record.
// Keys the box did not change keep whatever another box saved. A config that is not a small
// regular file, or that Git cannot read, saves nothing, and so does a box whose settings would
// take the record over its bounds: the record then stays as it was.
func harvestGitSettings(root, repo, dir string, start gitSettingsStart, view gitConfigView) {
	initial := start.Initial
	final, ok := readBoxGitConfig(dir)
	if !ok || bytes.Equal(final, initial) {
		return
	}
	left, err := listGitConfigBytes(root, final)
	if err != nil {
		return
	}
	given, err := listGitConfigBytes(root, initial)
	if err != nil {
		return
	}
	changed := map[string][]string{}
	for key := range left {
		if _, had := given[key]; !had {
			given[key] = nil // a key the box added is compared with no values
		}
	}
	for key, before := range given {
		if after := left[key]; savableGitKey(key) && !slices.Equal(before, after) && savableGitValues(key, after) {
			changed[key] = after
		}
	}
	if len(changed) == 0 {
		return
	}
	_ = updateSavedGitSettings(root, repo, func(saved map[string]savedGitSetting) bool {
		hostConfig, _, err := view.read(repo, &start.Source, nil)
		if err != nil {
			return false
		}
		host, err := listGitConfigBytes(root, hostConfig)
		if err != nil {
			return false
		}
		modified := false
		for key, values := range changed {
			base, overlaid := start.Bases[key]
			if !overlaid {
				base = given[key]
			}
			// Old records did not distinguish an overlay from the underlying
			// host value. A known overlay is not evidence of the host's base.
			if prior, ok := saved[key]; start.legacy && ok && prior.Source == start.Source && slices.Equal(given[key], prior.Values) {
				base = prior.Base
			}
			// A host edit wins even when an older box exits last.
			if !slices.Equal(base, host[key]) {
				continue
			}
			if slices.Equal(values, host[key]) {
				if prior, ok := saved[key]; !ok || prior.Source != start.Source {
					continue
				}
				delete(saved, key)
			} else {
				saved[key] = savedGitSetting{Source: start.Source, Values: append([]string{}, values...), Base: append([]string{}, host[key]...)}
			}
			modified = true
		}
		return modified
	})
}

// updateSavedGitSettings changes the record under its lock, so two boxes that end at once both
// land. The later one wins for a key both changed from the same host value. A change over the
// bounds is not written.
func updateSavedGitSettings(root, repo string, change func(map[string]savedGitSetting) bool) error {
	lock, err := os.OpenFile(filepath.Join(root, "saved.lock"), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	saved := loadSavedGitSettings(root)
	if saved == nil {
		saved = map[string]savedGitSetting{}
	}
	if !change(saved) {
		return nil
	}
	if !savedGitSettingsFit(saved) {
		return errors.New("the saved Git settings would pass their bounds")
	}
	data, err := json.MarshalIndent(savedGitSettings{Version: gitSettingsVersion, Repo: repo, Settings: saved}, "", "  ")
	if err != nil {
		return err
	}
	next, err := os.CreateTemp(root, "saved-*.json")
	if err != nil {
		return err
	}
	_, err = next.Write(append(data, '\n'))
	if closeErr := next.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(next.Name(), savedGitSettingsPath(root))
	}
	if err != nil {
		_ = os.Remove(next.Name())
	}
	return err
}

// linkGitSettings links every entry of the project's .git but its config into the box's common
// folder, by the path it has in the box, so Git reaches the project's objects, refs, hooks and the
// rest through it.
func linkGitSettings(common, gitDir, boxGit string) error {
	entries, err := os.ReadDir(gitDir)
	if err != nil {
		return err
	}
	names := slices.Clone(gitSettingsLinks)
	for _, entry := range entries {
		// Git's lock files come and go, and config is the one file the box has its own of.
		if name := entry.Name(); name != "config" && !strings.HasSuffix(name, ".lock") && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	for _, name := range names {
		if err := os.Symlink(boxGit+"/"+name, filepath.Join(common, name)); err != nil {
			return err
		}
	}
	return nil
}

// gitSettingsArgs are the runtime options that give a box its private folder and the launcher.
func gitSettingsArgs(dir, launcher, workdir string) []string {
	return []string{
		"--mount", networkMount("bind", dir, GitSettingsPath, false),
		"-v", launcher + ":" + GitLauncherPath + ":ro",
		"-e", "COOP_GIT_PROJECT=" + workdir + "/.git",
		"-e", "COOP_GIT_COMMON=" + gitSettingsCommon,
		"-e", "COOP_GIT_EXEC=" + gitSettingsExec,
	}
}

// GitLauncherScript is the `git` a box finds first on PATH.
func GitLauncherScript() string {
	return strings.ReplaceAll(gitLauncherScript, "@LAUNCHER@", GitLauncherPath)
}

// Apple assigns new inode numbers to a private checkout on each launch.
// Sparse checkout can mistake a clean file for an edit. A rebase abort
// can rewrite it from scratch. Refresh the stat cache in the same guest
// and repository. The original command still decides how to handle real edits.
func appleCheckoutGitScript() string {
	return strings.ReplaceAll(appleCheckoutGit, "@LAUNCHER@", GitLauncherPath)
}

// Docker Desktop can change a file's guest inode between checkout and the
// first pick. Git then refuses its own clean file and queues the pick again.
// Only the resolver's exact invocation may resume, once. Let Git refresh the
// index without relaxing its normal stat checks or staging anything.
func rebaseGitScript(root, head, onto string) string {
	if !forkspace.ValidObjectID(head) || !forkspace.ValidObjectID(onto) {
		return ""
	}
	return strings.NewReplacer("@LAUNCHER@", GitLauncherPath, "@ROOT@", shellword.Quote(root), "@HEAD@", head, "@ONTO@", onto).Replace(rebaseGit)
}

const rebaseGit = `#!/bin/sh
` + findRealGit + `
state=.git/rebase-merge
if [ "$#" -ne 2 ] || [ "$1" != rebase ] || [ "$2" != @ONTO@ ] ||
	[ -n "$GIT_DIR$GIT_WORK_TREE$GIT_INDEX_FILE$GIT_COMMON_DIR" ] || [ ! . -ef @ROOT@ ] ||
	[ ! -d .git ] || [ -e "$state" ] || [ -e .git/rebase-apply ] ||
	[ "$("$real" rev-parse HEAD)" != @HEAD@ ]; then
	exec "$real" "$@"
fi

"$real" "$@" && exit 0
rc=$?
rescheduled() {
	[ -d "$state" ] && [ ! -e "$state/stopped-sha" ] || return 1
	[ "$(cat "$state/orig-head")" = @HEAD@ ] && [ "$(cat "$state/onto")" = @ONTO@ ] || return 1
	[ "$(cat .git/HEAD)" = @ONTO@ ] || return 1
	IFS= read -r next < "$state/git-rebase-todo" || return 1
	case "$next" in
		pick\ *) [ "$(cat "$state/done")" = "$next" ] || return 1 ;;
		*) return 1 ;;
	esac
	changes=$(GIT_OPTIONAL_LOCKS=1 "$real" status --porcelain --untracked-files=normal --ignore-submodules=none) || return 1
	[ -z "$changes" ]
}
if [ "$rc" -eq 1 ] && rescheduled; then
	echo "co:op: Git rescheduled the first pick with a clean checkout. Continuing once." >&2
	exec "$real" rebase --continue
fi
exit "$rc"
`

const findRealGit = `# The real Git is the first one on PATH that is not this launcher.
real=
rest=$PATH:
while [ -n "$rest" ]; do
	dir=${rest%%:*}
	rest=${rest#*:}
	[ -n "$dir" ] && [ -x "$dir/git" ] && [ ! -d "$dir/git" ] || continue
	if [ "$dir/git" -ef "$0" ] || [ "$dir/git" -ef "@LAUNCHER@" ]; then
		continue
	fi
	real=$dir/git
	break
done
[ -n "$real" ] || real=/usr/bin/git
if [ ! -x "$real" ] || [ "$real" -ef "$0" ]; then
	echo "git: no Git found on PATH" >&2
	exit 127
fi

`

const appleCheckoutGit = `#!/bin/sh
` + findRealGit + `
refresh_checkout() {
	# Rotate the global options to the back, preserving argument boundaries.
	n=0
	take=
	for arg do
		shift
		if [ -n "$take" ]; then
			take=
		else
			case $arg in
			-C | -c | --git-dir | --work-tree | --namespace | --config-env | --super-prefix | --shallow-file | --attr-source) take=1 ;;
			--help | -h | --version | -v | --exec-path) return ;;
			-*) ;;
			sparse-checkout | rebase)
				[ "$#" -gt "$n" ] || return
				case $arg/$1 in
				sparse-checkout/set | sparse-checkout/add | sparse-checkout/disable | sparse-checkout/reapply | sparse-checkout/init | rebase/--abort) ;;
				*) return ;;
				esac
				while [ "$#" -gt "$n" ]; do shift; done
				set -- "$@" update-index -q --unmerged --ignore-submodules --refresh
				# On the first lookup virtiofs can still report root as
				# owner. Refresh again before abort resets the worktree.
				if [ "$arg" = rebase ]; then
					"$real" "$@" </dev/null >/dev/null 2>&1
				fi
				"$real" "$@" </dev/null >/dev/null 2>&1
				return
				;;
			*) return ;;
			esac
		fi
		set -- "$@" "$arg"
		n=$((n+1))
	done
}
refresh_checkout "$@"
exec "$real" "$@"
`

const gitLauncherScript = `#!/bin/sh
# co:op's git launcher. A box cannot write the project's .git/config, because Git on the host
# runs what that file names. So co:op mounts a private common Git folder (COOP_GIT_COMMON) that
# holds a config of the box's own and links to the rest of the project's Git folder
# (COOP_GIT_PROJECT). This launcher makes Git use that folder for the project's repository, and
# for no other: with the variable set for every repository, they would all share the project's
# objects, refs and settings.
#
# The common case, a command run inside the project, is decided with the shell's own tests and
# starts no other program. Whatever goes wrong here, the real Git runs with the arguments it got.

` + findRealGit + `
# Not a co:op box with a private folder.
[ -n "${COOP_GIT_COMMON:-}" ] && [ -n "${COOP_GIT_PROJECT:-}" ] || exec "$real" "$@"

# A common folder the caller chose is the caller's. One that is this box's own was set by this
# launcher for a Git that then started this command, from a hook, an alias or a test run, and
# this command may be for another repository. So it is dropped and decided again.
if [ -n "${GIT_COMMON_DIR+set}" ]; then
	[ "$GIT_COMMON_DIR" = "$COOP_GIT_COMMON" ] || exec "$real" "$@"
	unset GIT_COMMON_DIR
fi

# The box's folder is gone or not whole: its launch was stopped and the folder was removed. Git
# then works on the project as it is, and only a command that saves a setting fails.
[ -f "$COOP_GIT_COMMON/config" ] || exec "$real" "$@"

# coop_git_scan reads the options before the command: the command, the folder Git starts from
# (-C), and a Git folder named outright (--git-dir, GIT_DIR, --bare). It fails when there is no
# command to run in a repository.
coop_git_scan() {
	command=
	start=${PWD:-}
	gitdir=${GIT_DIR:-}
	bare=
	take=
	for arg do
		shift
		case $take in
		C)
			take=
			case $arg in
			"") ;;
			/*) start=$arg ;;
			*) start=$start/$arg ;;
			esac
			continue
			;;
		g)
			take=
			gitdir=$arg
			continue
			;;
		x)
			take=
			continue
			;;
		esac
		case $arg in
		-C) take=C ;;
		--git-dir) take=g ;;
		--git-dir=*) gitdir=${arg#--git-dir=} ;;
		--bare) bare=1 ;;
		-c | --work-tree | --namespace | --config-env | --super-prefix | --shallow-file | --attr-source) take=x ;;
		-h | -v | --help | --version | --exec-path | --html-path | --man-path | --info-path | --list-cmds=*) return 1 ;;
		-*) ;;
		*)
			command=$arg
			case $command in
			init | init-db)
				# init does not discover the enclosing repository. Keep a
				# reinit of this checkout on the private config, but never
				# lend it to a new child or bare repository.
				if coop_git_reinit "$@"; then
					GIT_COMMON_DIR=$COOP_GIT_COMMON
					export GIT_COMMON_DIR
				fi
				return 1
				;;
			esac
			return 0
			;;
		esac
	done
	return 1
}

coop_git_reinit() {
	[ -z "$bare" ] || return 1
	target=
	while [ "$#" -gt 0 ]; do
		case $1 in
		-q | --quiet | --no-quiet | -b?* | --initial-branch=* | --template=* | --object-format=* | --ref-format=* | --shared | --shared=*) ;;
		-b | --initial-branch | --template | --object-format | --ref-format)
			[ "$#" -ge 2 ] || return 1
			shift ;;
		--) shift; break ;;
		-*) return 1 ;;
		*) [ -z "$target" ] || return 1; target=$1 ;;
		esac
		shift
	done
	if [ "$#" -gt 0 ]; then
		[ "$#" -eq 1 ] && [ -z "$target" ] || return 1
		target=$1
	fi
	case $target in
	/*) dest=$target ;;
	*) dest=$start/${target:-.} ;;
	esac
	case $gitdir in
	/*) dest=$gitdir ;;
	*) dest=$dest/${gitdir:-.git} ;;
	esac
	[ "$dest" -ef "$COOP_GIT_PROJECT" ]
}

# coop_git_common_of sets where for a Git folder: "project" when its common folder is the
# project's .git, "other" when it is another repository's, and nothing when it is no Git folder.
# A linked worktree's folder names its common folder in a file.
coop_git_common_of() {
	common=$1
	if [ -f "$1/commondir" ]; then
		line=
		IFS= read -r line <"$1/commondir" || :
		case $line in
		"") ;;
		/*) common=$line ;;
		*) common=$1/$line ;;
		esac
	fi
	if [ "$common" -ef "$COOP_GIT_PROJECT" ]; then
		where=project
	elif [ -f "$1/HEAD" ]; then
		where=other
	fi
}

# coop_git_where finds the repository this call addresses, as Git would: the Git folder it was
# given, or the nearest .git above the folder it starts from. It leaves where empty when only Git
# can say.
coop_git_where() {
	common=
	where=
	root=
	[ -z "${GIT_CEILING_DIRECTORIES:-}" ] || return 0
	case $start in
	/*) ;;
	*) return 0 ;;
	esac
	if [ -n "$gitdir" ]; then
		case $gitdir in
		/*) ;;
		*) gitdir=$start/$gitdir ;;
		esac
		coop_git_common_of "$gitdir"
		return 0
	fi
	dir=$start
	while :; do
		case $dir in
		?*/) dir=${dir%/} ;;
		*) break ;;
		esac
	done
	# The shell's idea of the current folder can be stale.
	[ "$dir" -ef . ] || [ "$start" != "${PWD:-}" ] && [ -d "$dir" ] || return 0
	if [ -n "$bare" ]; then
		coop_git_common_of "$dir"
		return 0
	fi
	while :; do
		if [ -f "$dir/.git" ]; then
			line=
			IFS= read -r line <"$dir/.git" || :
			case $line in
			"gitdir: /"*) coop_git_common_of "${line#gitdir: }" ;;
			"gitdir: "*) coop_git_common_of "$dir/${line#gitdir: }" ;;
			esac
			root=$dir
			return 0
		fi
		if [ -d "$dir/.git" ]; then
			coop_git_common_of "$dir/.git"
			root=$dir
			return 0
		fi
		# Inside a Git folder, or a repository with no work tree.
		if [ -f "$dir/HEAD" ] && { [ -d "$dir/objects" ] || [ -f "$dir/commondir" ]; }; then
			coop_git_common_of "$dir"
			return 0
		fi
		case $dir in
		/ | "")
			where=other
			return 0
			;;
		esac
		parent=${dir%/*}
		[ -n "$parent" ] || parent=/
		# Through a link the folder above is another one than the path says: let Git say.
		[ "$dir/.." -ef "$parent" ] || return 0
		dir=$parent
	done
}

# coop_git_probe asks the real Git for the common folder, with the options that choose the
# repository. It is for the cases the tests above leave open.
coop_git_probe() {
	take=
	seen=
	for arg do
		shift
		[ -z "$seen" ] || continue
		if [ -n "$take" ]; then
			take=
			set -- "$@" "$arg"
			continue
		fi
		case $arg in
		-C | -c | --git-dir | --work-tree | --namespace | --config-env)
			take=1
			set -- "$@" "$arg"
			;;
		--git-dir=* | --work-tree=* | --namespace=* | --config-env=* | --bare) set -- "$@" "$arg" ;;
		--super-prefix | --shallow-file | --attr-source) take=1 ;;
		-*) ;;
		*) seen=1 ;;
		esac
	done
	"$real" "$@" rev-parse --path-format=absolute --git-common-dir 2>/dev/null
}

# coop_git_builtin reports whether a word is a command of Git's own. Git runs one of these whatever
# an alias of the same name says, so the word needs no lookup.
coop_git_builtin() {
	case $1 in
	add | am | annotate | apply | archive | bisect | blame | branch | bundle | cat-file | check-attr | \
		check-ignore | check-mailmap | check-ref-format | checkout | checkout-index | cherry | cherry-pick | \
		clean | clone | column | commit | commit-graph | commit-tree | config | count-objects | credential | \
		describe | diagnose | diff | diff-files | diff-index | diff-tree | difftool | fast-export | \
		fast-import | fetch | fetch-pack | fmt-merge-msg | for-each-ref | for-each-repo | format-patch | \
		fsck | gc | grep | hash-object | help | hook | index-pack | init | init-db | interpret-trailers | \
		log | ls-files | ls-remote | ls-tree | mailinfo | mailsplit | maintenance | merge | merge-base | \
		merge-file | merge-index | merge-tree | mergetool | mktag | mktree | multi-pack-index | mv | \
		name-rev | notes | pack-objects | pack-refs | patch-id | prune | pull | push | range-diff | \
		read-tree | rebase | receive-pack | reflog | refs | remote | repack | replace | replay | rerere | \
		reset | restore | rev-list | rev-parse | revert | rm | send-pack | shortlog | show | show-branch | \
		show-index | show-ref | sparse-checkout | stash | status | stripspace | submodule | switch | \
		symbolic-ref | tag | unpack-file | unpack-objects | update-index | update-ref | \
		update-server-info | upload-archive | upload-pack | var | verify-commit | verify-pack | \
		verify-tag | version | whatchanged | worktree | write-tree | lfs)
		return 0
		;;
	esac
	return 1
}

# coop_git_alias replaces a command that is an alias with the command it runs, so an alias for
# "worktree" or "clone" is treated as that command. An alias that runs a shell command stays:
# the Git it starts comes back here. It keeps each alias it followed, for a command that then
# runs without the private folder and so without the config the alias may be saved in.
coop_git_alias() {
	expansion=
	name1=
	name2=
	name3=
	name4=
	# shellcheck disable=SC2034 # try only counts
	for try in 1 2 3 4; do
		coop_git_builtin "$command" && return
		value=$(GIT_COMMON_DIR=$COOP_GIT_COMMON "$real" --git-dir="$COOP_GIT_PROJECT" config --get "alias.$command" 2>/dev/null) || return
		case $value in
		"" | "!"*) return ;;
		esac
		case $try in
		1) name1=$command value1=$value ;;
		2) name2=$command value2=$value ;;
		3) name3=$command value3=$value ;;
		4) name4=$command value4=$value ;;
		esac
		expansion=$value
		set -f
		# shellcheck disable=SC2086 # split the alias into words
		set -- $value
		set +f
		command=$1
	done
}

# coop_git_exec makes Git start its own programs, and so every "git" a hook or an alias runs,
# through this launcher: Git puts its exec folder first on PATH for what it starts. The folder is
# filled once per box with links to the real one's programs, around the launcher as "git".
coop_git_exec() {
	[ -n "${COOP_GIT_EXEC:-}" ] || return 0
	if [ -n "${GIT_EXEC_PATH+set}" ] && [ "$GIT_EXEC_PATH" != "$COOP_GIT_EXEC" ]; then
		return 0
	fi
	if [ ! -e "$COOP_GIT_EXEC/.ready" ]; then
		[ "$COOP_GIT_EXEC/git" -ef "$0" ] || [ "$COOP_GIT_EXEC/git" -ef "@LAUNCHER@" ] || return 0
		core=$(
			unset GIT_EXEC_PATH
			"$real" --exec-path 2>/dev/null
		) || return 0
		[ -d "$core" ] || return 0
		# "git" is there already, so this leaves it and links the rest.
		ln -s "$core"/* "$COOP_GIT_EXEC"/ 2>/dev/null
		: >"$COOP_GIT_EXEC/.ready" || return 0
	fi
	GIT_EXEC_PATH=$COOP_GIT_EXEC
	export GIT_EXEC_PATH
}

# coop_git_lfs reports whether this command stores Git LFS objects: "git lfs" itself, or any
# command in a checkout whose .gitattributes names the LFS filter, where Git LFS is installed.
coop_git_lfs() {
	[ "$command" != lfs ] || return 0
	[ -n "$root" ] && [ -f "$root/.gitattributes" ] && command -v git-lfs >/dev/null 2>&1 || return 1
	while IFS= read -r line || [ -n "$line" ]; do
		case $line in
		*filter=lfs*) return 0 ;;
		esac
	done <"$root/.gitattributes"
	return 1
}

# coop_git_output sets rewrite for the two commands that print the common folder's path: "git
# rev-parse --git-common-dir" and "git worktree list", whose main worktree is that folder's
# parent. A tool that finds the main checkout from either would get the private folder. Output
# that ends each entry with a NUL (-z) is left as it is.
coop_git_output() {
	rewrite=
	case $command in
	rev-parse) wanted=--git-common-dir ;;
	worktree) wanted=list ;;
	*) return ;;
	esac
	found=
	set -f
	# shellcheck disable=SC2086 # the words of an alias count too
	set -- "$@" $expansion
	set +f
	for arg do
		case $arg in
		-z) return ;;
		"$wanted") found=1 ;;
		esac
	done
	[ -z "$found" ] || rewrite=$command
}

# coop_git_paths copies Git's output and puts the project's path where a line is the private one.
coop_git_paths() {
	from=${COOP_GIT_COMMON%/.git}
	to=${COOP_GIT_PROJECT%/.git}
	while IFS= read -r line || [ -n "$line" ]; do
		case $rewrite:$line in
		"rev-parse:$COOP_GIT_COMMON") line=$COOP_GIT_PROJECT ;;
		"worktree:worktree $from") line="worktree $to" ;;
		"worktree:$from "*) line=$to${line#"$from"} ;;
		esac
		printf '%s\n' "$line"
	done
}

# A nested module has its own common directory. Let its submodule
# commands use the launcher without inheriting the parent's settings.
coop_git_module() {
	[ -n "$common" ] || return 1
	module=$(CDPATH='' cd "$common" 2>/dev/null && pwd -P) || return 1
	project=$(CDPATH='' cd "$COOP_GIT_PROJECT" 2>/dev/null && pwd -P) || return 1
	case $module in
	"$project"/modules/* | "$project"/worktrees/*/modules/*) return 0 ;;
	esac
	return 1
}

# Use the managed helper only for the distro Git it was built with.
# It skips a redundant core.worktree write, never the update itself.
coop_git_managed() {
	helper=/usr/local/libexec/coop-module-git
	[ -x "$helper/git" ] || return 1
	[ "$real" -ef /usr/bin/git ] || [ "$real" -ef /usr/lib/git-core/git ] || return 1
	/usr/bin/sha256sum --status -c "$helper/package.sha256"
}

coop_git_update_helper() {
	[ "${1:-}" != -C ] || shift 2
	[ "${1:-}" = submodule--helper ] && [ "${2:-}" = update ] || return 0
	real=$helper/git
}

coop_git_scan "$@" || exec "$real" "$@"
coop_git_where
if [ -z "$where" ]; then
	found=$(coop_git_probe "$@") || found=
	case $found in
	/*)
		common=$found
		[ "$found" -ef "$COOP_GIT_PROJECT" ] && where=project
		;;
	esac
fi
if [ "$where" != project ]; then
	case $command in
	submodule | submodule--helper)
		if coop_git_module && coop_git_managed; then
			coop_git_exec
			coop_git_update_helper "$@"
		fi
		;;
	esac
	exec "$real" "$@"
fi

coop_git_alias
case $command in
# These make or serve another repository, named in their arguments, from wherever they run.
clone | init | init-db | upload-pack | receive-pack | upload-archive | daemon | http-backend | shell)
	[ -z "$name4" ] || set -- -c "alias.$name4=$value4" "$@"
	[ -z "$name3" ] || set -- -c "alias.$name3=$value3" "$@"
	[ -z "$name2" ] || set -- -c "alias.$name2=$value2" "$@"
	[ -z "$name1" ] || set -- -c "alias.$name1=$value1" "$@"
	exec "$real" "$@"
	;;
esac

GIT_COMMON_DIR=$COOP_GIT_COMMON
export GIT_COMMON_DIR
coop_git_exec
if [ "$command" = submodule--helper ] && coop_git_managed; then
	coop_git_update_helper "$@"
fi

# Git reaches these folders of the project through links in the private folder, and neither Git
# LFS nor "git worktree add" can create a folder through a link, so they are made in the project
# when a command first needs them.
if [ ! -d "$COOP_GIT_PROJECT/lfs" ] && coop_git_lfs; then
	mkdir "$COOP_GIT_PROJECT/lfs" 2>/dev/null
fi
coop_git_output "$@"
if [ -n "$rewrite" ]; then
	# Git's exit status comes back on its own descriptor, since a pipe gives the status of its
	# last command. Descriptor 3 is this launcher's output. Errors go straight to the caller.
	exec 3>&1
	status=$({ {
		"$real" "$@" 3>&- 4>&-
		echo $? >&4
	} | coop_git_paths >&3 3>&- 4>&-; } 4>&1)
	exit "${status:-1}"
fi
[ "$command" = worktree ] || exec "$real" "$@"
[ -d "$COOP_GIT_PROJECT/worktrees" ] || mkdir "$COOP_GIT_PROJECT/worktrees" 2>/dev/null

# "git worktree add" records the common folder's path in the new worktree's .git file. That
# would be the private folder, which the host and the next box do not have, so the worktree would
# be broken there. Point each such file at the project's Git folder, where the worktree's folder
# really is.
"$real" "$@"
status=$?
project=$(cd "$COOP_GIT_PROJECT" 2>/dev/null && pwd -P) || exit "$status"
private=$(cd "$COOP_GIT_COMMON" 2>/dev/null && pwd -P) || exit "$status"
for entry in "$project"/worktrees/*/gitdir; do
	[ -f "$entry" ] || continue
	file=
	IFS= read -r file <"$entry" || [ -n "$file" ] || continue
	[ -f "$file" ] && [ ! -L "$file" ] || continue
	line=
	IFS= read -r line <"$file" || [ -n "$line" ] || continue
	name=${entry%/gitdir}
	name=${name##*/}
	case $line in
	"gitdir: $COOP_GIT_COMMON/worktrees/$name" | "gitdir: $private/worktrees/$name")
		printf 'gitdir: %s/worktrees/%s\n' "$project" "$name" >"$file"
		;;
	esac
done
exit "$status"
`
