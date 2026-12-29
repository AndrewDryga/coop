package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// gitSettingsProject is a repository with one commit and a remote in its config, with co:op's state in a
// folder of the test's own.
func gitSettingsProject(t *testing.T) (string, func(...string)) {
	t.Helper()
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	repo, git := gitrepo.New(t)
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	git("commit", "-q", "--allow-empty", "-m", "base")
	git("remote", "add", "origin", "/host/origin.git")
	git("config", "branch.main.remote", "origin")
	git("config", "branch.main.merge", "refs/heads/main")
	return repo, git
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func folderNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// boxGitConfig runs `git config` on a box's private config, as Git in the box would write it.
func boxGitConfig(t *testing.T, s *gitSettings, args ...string) {
	t.Helper()
	if out, err := forkspace.ConfigFile(filepath.Join(s.dir, ".git", "config"), args...); err != nil {
		t.Fatalf("git config %v: %v\n%s", args, err, out)
	}
}

// nothingMounted is the runtime's answer when no container binds a box's folder.
func nothingMounted() ([]string, error) { return nil, nil }

func prepared(t *testing.T, repo string) *gitSettings {
	t.Helper()
	s, err := prepareGitSettings(repo, gitConfigView{workdir: repo}, nothingMounted)
	if err != nil || s == nil {
		t.Fatalf("prepareGitSettings = %v, %v", s, err)
	}
	return s
}

func boxConfigList(t *testing.T, s *gitSettings) gitConfigValues {
	t.Helper()
	values, err := listGitConfig(filepath.Join(s.dir, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	return values
}

func savedSettings(t *testing.T, repo string) map[string][]string {
	t.Helper()
	root, err := gitSettingsRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	root, _ = filepath.EvalSymlinks(root)
	saved := map[string][]string{}
	for key, setting := range loadSavedGitSettings(root) {
		saved[key] = setting.Values
	}
	return saved
}

// boxWrites appends config text to a box's private config, as a program in the box can.
func boxWrites(t *testing.T, s *gitSettings, text string) {
	t.Helper()
	file, err := os.OpenFile(filepath.Join(s.dir, ".git", "config"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(text); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

// countGit puts a git on PATH that counts how often the host starts Git, and returns the count.
func countGit(t *testing.T) func() int {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin, count := t.TempDir(), filepath.Join(t.TempDir(), "count")
	script := "#!/bin/sh\necho >>'" + count + "'\nexec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() int {
		data, _ := os.ReadFile(count)
		_ = os.Remove(count)
		return len(data)
	}
}

func TestSavableGitSettings(t *testing.T) {
	for key, want := range map[string]bool{
		"remote.origin.url": true, "remote.origin.pushurl": true, "remote.origin.fetch": true, "remote.origin.push": true,
		"remote.origin.tagopt": true, "remote.my.fork.url": true, "branch.main.remote": true, "branch.main.merge": true,
		"branch.feature/x.rebase": true, "submodule.lib.url": true, "submodule.lib.active": true, "user.name": true, "user.email": true,
		// Each of these names a program, or a file Git reads programs from.
		"remote.origin.uploadpack": false, "remote.origin.receivepack": false, "remote.origin.vcs": false, "remote.origin.proxy": false,
		"submodule.lib.update": false, "core.fsmonitor": false, "core.sshcommand": false, "core.hookspath": false, "core.pager": false,
		"core.editor": false, "core.sparsecheckout": false, "alias.st": false, "filter.lfs.clean": false, "diff.x.textconv": false,
		"merge.x.driver": false, "credential.helper": false, "include.path": false, "includeif.gitdir:/x.path": false,
		"url.ext::sh.insteadof": false, "gpg.program": false, "user.signingkey": false, "sequence.editor": false,
		"uploadpack.packobjectshook": false, "extensions.worktreeconfig": false,
		// Shapes that are not a key of the list.
		"remote.url": false, "user.x.name": false, "url": false, ".url": false, "remote.a\nb.url": false, "remote.a\x7fb.url": false,
	} {
		if got := savableGitKey(key); got != want {
			t.Errorf("savableGitKey(%q) = %t, want %t", key, got, want)
		}
	}
	for _, tc := range []struct {
		key    string
		values []string
		want   bool
	}{
		{"remote.origin.url", []string{"https://example.com/a.git", "/path with space"}, true},
		{"remote.origin.url", nil, true}, // a removal
		{"remote.origin.url", []string{"ext::sh -c 'touch /tmp/x'"}, false},
		{"remote.origin.pushurl", []string{"ok", "ext::sh"}, false},
		{"remote.origin.url", []string{"--upload-pack=touch /tmp/x"}, false},
		{"submodule.lib.url", []string{"ext::sh"}, false},
		{"branch.main.remote", []string{"ext::sh"}, false},
		{"branch.main.remote", []string{"-x"}, false},
		{"remote.origin.tagopt", []string{"--no-tags"}, true},
		{"remote.origin.fetch", []string{"+refs/heads/*:refs/remotes/origin/*"}, true},
		{"user.name", []string{"two\nlines"}, false},
		{"user.email", []string{"a\x00b"}, false},
		{"user.name", []string{"Ada Lovelace"}, true},
	} {
		if got := savableGitValues(tc.key, tc.values); got != tc.want {
			t.Errorf("savableGitValues(%q, %q) = %t, want %t", tc.key, tc.values, got, tc.want)
		}
	}
}

func TestReadRegularFileIsBounded(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, size int) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	if data, ok := readRegularFile(write("fits", 64), 64); !ok || len(data) != 64 {
		t.Fatalf("a file at the limit = %d bytes, %t", len(data), ok)
	}
	if _, ok := readRegularFile(write("large", 65), 64); ok {
		t.Fatal("a file over the limit was read")
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(filepath.Join(dir, "fits"), link); err != nil {
		t.Fatal(err)
	}
	pipe := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(pipe, 0o644); err != nil {
		t.Fatal(err)
	}
	// A pipe with no writer would hold a plain open forever.
	for _, path := range []string{link, pipe, dir, filepath.Join(dir, "missing")} {
		if _, ok := readRegularFile(path, 64); ok {
			t.Errorf("%s was read as a regular file", path)
		}
	}
}

// Every launch builds a new folder: the project's config as it is, a link to each other entry of
// its .git by the path it has in the box, and nothing changed in the project.
func TestPrepareGitSettingsBuildsAFreshFolder(t *testing.T) {
	repo, git := gitSettingsProject(t)
	git("config", "include.path", "../shared.gitconfig")
	git("config", "--add", "include.path", "/abs/shared.gitconfig")
	git("config", "after.include", "set after it")
	for _, name := range []string{"ORIG_HEAD", "index.lock"} {
		if err := os.WriteFile(filepath.Join(repo, ".git", name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	hostConfig := readFile(t, filepath.Join(repo, ".git", "config"))
	before := folderNames(t, filepath.Join(repo, ".git"))

	s, err := prepareGitSettings(repo, gitConfigView{workdir: "/work"}, nothingMounted)
	if err != nil || s == nil {
		t.Fatalf("prepareGitSettings = %v, %v", s, err)
	}
	if info, err := os.Stat(s.dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("private folder mode = %v, %v, want 0700", info, err)
	}
	// The config is the project's, key for key. Only a relative include is rewritten, because Git
	// would read it from the private folder.
	values := boxConfigList(t, s)
	want, err := listGitConfig(filepath.Join(repo, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	want["include.path"] = []string{"/work/.git/../shared.gitconfig", "/abs/shared.gitconfig"}
	if !maps.EqualFunc(values, want, slices.Equal[[]string]) {
		t.Fatalf("the box's config = %q, want %q", values, want)
	}
	// The include stays where it was: a setting after it still wins over the included file.
	text := readFile(t, filepath.Join(s.dir, ".git", "config"))
	include, after := strings.Index(text, "path = /work/.git/../shared.gitconfig"), strings.Index(text, "[after]")
	if include < 0 || after < include || strings.Index(text, "path = /abs/shared.gitconfig") < include {
		t.Fatalf("the include moved in the box's config:\n%s", text)
	}
	common := filepath.Join(s.dir, ".git")
	for _, name := range append([]string{"ORIG_HEAD"}, gitSettingsLinks...) {
		if target, err := os.Readlink(filepath.Join(common, name)); err != nil || target != "/work/.git/"+name {
			t.Errorf("link %s = %q, %v", name, target, err)
		}
	}
	if info, err := os.Lstat(filepath.Join(common, "config")); err != nil || !info.Mode().IsRegular() {
		t.Errorf("the box's config is not a file of its own: %v, %v", info, err)
	}
	if _, err := os.Lstat(filepath.Join(common, "index.lock")); !os.IsNotExist(err) {
		t.Errorf("a lock file is linked: %v", err)
	}
	if target, err := os.Readlink(filepath.Join(s.dir, "exec", "git")); err != nil || target != GitLauncherPath {
		t.Errorf("exec/git = %q, %v, want the launcher", target, err)
	}
	// A launch changes nothing in the project's .git.
	if got := readFile(t, filepath.Join(repo, ".git", "config")); got != hostConfig {
		t.Fatalf("the project's config changed:\n%s", got)
	}
	if got := folderNames(t, filepath.Join(repo, ".git")); !slices.Equal(got, before) {
		t.Fatalf("the project's .git = %q, was %q", got, before)
	}

	// A second box of the same checkout gets a folder of its own.
	other := prepared(t, repo)
	if other.dir == s.dir {
		t.Fatal("two boxes share one private folder")
	}
	boxes := filepath.Dir(s.dir)
	s.close()
	other.close()
	if left := folderNames(t, boxes); len(left) != 0 {
		t.Fatalf("closed boxes left %q", left)
	}
}

func TestPrepareGitSettingsSkipsAGitFolderThatIsNotOne(t *testing.T) {
	state := t.TempDir()
	t.Setenv(ServiceStateRootEnv, state)
	elsewhere := t.TempDir()
	if err := os.MkdirAll(filepath.Join(elsewhere, "gitdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, plant := range map[string]func(path string) error{
		"none": func(string) error { return nil },
		"file": func(path string) error { return os.WriteFile(path, []byte("gitdir: /elsewhere\n"), 0o644) },
		"link": func(path string) error { return os.Symlink(filepath.Join(elsewhere, "gitdir"), path) },
	} {
		repo := t.TempDir()
		if err := plant(filepath.Join(repo, ".git")); err != nil {
			t.Fatal(err)
		}
		if s, err := prepareGitSettings(repo, gitConfigView{workdir: repo}, nothingMounted); err != nil || s != nil {
			t.Errorf("%s: prepareGitSettings = %v, %v, want no folder and no error", name, s, err)
		}
	}
	if entries, _ := os.ReadDir(state); len(entries) != 0 {
		t.Errorf("a skipped project left state behind: %v", entries)
	}
	// A config that is not a small regular file is not copied, and the launch says so.
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".git", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if s, err := prepareGitSettings(repo, gitConfigView{workdir: repo}, nothingMounted); err == nil || s != nil {
		t.Errorf("a folder as config: prepareGitSettings = %v, %v, want an error", s, err)
	}
}

// What a box saves is read when it ends: the data-only keys it changed are kept for the next box,
// and nothing that names a command is.
func TestGitSettingsHarvestKeepsDataOnly(t *testing.T) {
	repo, _ := gitSettingsProject(t)
	hostConfig := readFile(t, filepath.Join(repo, ".git", "config"))
	s := prepared(t, repo)
	// Ordinary work in the box.
	boxGitConfig(t, s, "remote.box.url", "/tmp/box.git")
	boxGitConfig(t, s, "remote.box.fetch", "+refs/heads/*:refs/remotes/box/*")
	boxGitConfig(t, s, "remote.box.tagopt", "--no-tags")
	boxGitConfig(t, s, "--replace-all", "remote.origin.url", "/host/moved.git")
	boxGitConfig(t, s, "branch.topic.remote", "box")
	boxGitConfig(t, s, "branch.topic.merge", "refs/heads/main")
	boxGitConfig(t, s, "--unset", "branch.main.merge")
	boxGitConfig(t, s, "user.name", "Box")
	// What a box could leave for a later one to run.
	boxGitConfig(t, s, "remote.box.uploadpack", "touch /tmp/ran")
	boxGitConfig(t, s, "remote.origin.receivepack", "touch /tmp/ran")
	boxGitConfig(t, s, "core.fsmonitor", "/tmp/payload")
	boxGitConfig(t, s, "core.sshCommand", "/tmp/payload")
	boxGitConfig(t, s, "alias.st", "!touch /tmp/ran")
	boxGitConfig(t, s, "credential.helper", "!touch /tmp/ran")
	boxGitConfig(t, s, "url.ext::sh -c x.insteadOf", "https://")
	boxGitConfig(t, s, "submodule.lib.update", "!touch /tmp/ran")
	boxGitConfig(t, s, "include.path", "/tmp/planted.gitconfig")
	boxGitConfig(t, s, "remote.evil.url", "ext::sh -c 'touch /tmp/ran'")
	boxGitConfig(t, s, "remote.dash.url", "--upload-pack=touch /tmp/ran")
	boxGitConfig(t, s, "branch.evil.remote", "ext::sh -c x")
	boxGitConfig(t, s, "user.email", "two\nlines")
	s.close()

	want := map[string][]string{
		"remote.box.url": {"/tmp/box.git"}, "remote.box.fetch": {"+refs/heads/*:refs/remotes/box/*"}, "remote.box.tagopt": {"--no-tags"},
		"remote.origin.url": {"/host/moved.git"}, "branch.topic.remote": {"box"}, "branch.topic.merge": {"refs/heads/main"},
		"branch.main.merge": {}, "user.name": {"Box"},
	}
	if got := savedSettings(t, repo); !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Fatalf("saved settings = %q, want %q", got, want)
	}
	if got := readFile(t, filepath.Join(repo, ".git", "config")); got != hostConfig {
		t.Fatalf("the project's config changed:\n%s", got)
	}

	// The next box: the project's config with exactly the saved settings on top.
	next := prepared(t, repo)
	defer next.close()
	values := boxConfigList(t, next)
	expected, err := listGitConfig(filepath.Join(repo, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	for key, saved := range want {
		if len(saved) == 0 {
			delete(expected, key)
		} else {
			expected[key] = saved
		}
	}
	if !maps.EqualFunc(values, expected, slices.Equal[[]string]) {
		t.Fatalf("the next box's config = %q, want %q", values, expected)
	}
}

// A key a box sets back to the project's own value is forgotten, and a box only speaks for the
// keys it changed, so two boxes at once both land.
func TestGitSettingsHarvestIsPerKey(t *testing.T) {
	repo, _ := gitSettingsProject(t)
	first, second := prepared(t, repo), prepared(t, repo)
	boxGitConfig(t, first, "remote.one.url", "/one")
	boxGitConfig(t, first, "user.name", "First")
	boxGitConfig(t, second, "remote.two.url", "/two")
	boxGitConfig(t, second, "user.name", "Second")
	first.close()
	second.close()
	want := map[string][]string{"remote.one.url": {"/one"}, "remote.two.url": {"/two"}, "user.name": {"Second"}}
	if got := savedSettings(t, repo); !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Fatalf("saved settings = %q, want %q", got, want)
	}
	// user.name is T in the project's config: back at that value there is nothing to keep.
	third := prepared(t, repo)
	if got := boxConfigList(t, third)["user.name"]; !slices.Equal(got, []string{"Second"}) {
		t.Fatalf("user.name in the next box = %q", got)
	}
	boxGitConfig(t, third, "user.name", "T")
	boxGitConfig(t, third, "--remove-section", "remote.one")
	third.close()
	want = map[string][]string{"remote.two.url": {"/two"}}
	if got := savedSettings(t, repo); !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Fatalf("saved settings after a revert = %q, want %q", got, want)
	}
}

// Whatever a box leaves where its config was, the host reads nothing it should not, saves
// nothing, and the next launch is as quick and whole as any.
func TestGitSettingsHarvestRefusesWhatIsNotASmallFile(t *testing.T) {
	repo, _ := gitSettingsProject(t)
	outside := t.TempDir()
	planted := "[remote \"planted\"]\n\turl = /planted\n"
	if err := os.WriteFile(filepath.Join(outside, "config"), []byte(planted), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, plant := range map[string]func(dir string) error{
		"a folder": func(dir string) error {
			return os.MkdirAll(filepath.Join(dir, ".git", "config", "deeper"), 0o755)
		},
		"a link to a file outside": func(dir string) error {
			return os.Symlink(filepath.Join(outside, "config"), filepath.Join(dir, ".git", "config"))
		},
		"a pipe": func(dir string) error { return syscall.Mkfifo(filepath.Join(dir, ".git", "config"), 0o644) },
		"a file over the limit": func(dir string) error {
			return os.WriteFile(filepath.Join(dir, ".git", "config"), append([]byte(planted), make([]byte, maxGitConfig)...), 0o644)
		},
		"a file Git cannot read": func(dir string) error {
			return os.WriteFile(filepath.Join(dir, ".git", "config"), []byte(planted+"[broken\n"), 0o644)
		},
		"a common folder that is a link out": func(dir string) error {
			if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
				return err
			}
			return os.Symlink(outside, filepath.Join(dir, ".git"))
		},
		"nothing": func(dir string) error { return os.RemoveAll(filepath.Join(dir, ".git")) },
	} {
		s := prepared(t, repo)
		if err := os.Remove(filepath.Join(s.dir, ".git", "config")); err != nil {
			t.Fatal(err)
		}
		if err := plant(s.dir); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		s.close()
		if got := savedSettings(t, repo); len(got) != 0 {
			t.Errorf("%s: saved %q", name, got)
		}
		if left := folderNames(t, filepath.Dir(s.dir)); len(left) != 0 {
			t.Errorf("%s: the closed box left %q", name, left)
		}
	}
	if got := readFile(t, filepath.Join(outside, "config")); got != planted {
		t.Fatalf("a file outside the box's folder changed: %q", got)
	}
}

// A launch that was killed leaves its box's folder. The next launch saves from it and removes it,
// with whatever the box put where a link was. A box that still runs is left alone.
func TestPrepareGitSettingsClearsTheFoldersOfDeadBoxes(t *testing.T) {
	repo, _ := gitSettingsProject(t)
	dead, live := prepared(t, repo), prepared(t, repo)
	defer live.close()
	boxGitConfig(t, dead, "remote.dead.url", "/dead")
	boxGitConfig(t, dead, "core.fsmonitor", "/tmp/payload")
	hooks := filepath.Join(dead.dir, ".git", "hooks")
	if err := os.Remove(hooks); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\ntouch /tmp/ran\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	boxGitConfig(t, live, "remote.live.url", "/live")
	dead.lock.Close() // what the kernel does when the launch dies

	// The launch died and its container may still run, with Git in it using the folder. The folder
	// stays while a container binds it, and while the runtime cannot say.
	for name, mounted := range map[string]func() ([]string, error){
		"a container binds it":        func() ([]string, error) { return []string{"/elsewhere", dead.dir}, nil },
		"the runtime spells it anew":  func() ([]string, error) { return []string{"/host_mnt" + dead.dir}, nil },
		"the runtime does not answer": func() ([]string, error) { return nil, errors.New("no runtime") },
		"nobody can ask":              nil,
	} {
		s, err := prepareGitSettings(repo, gitConfigView{workdir: repo}, mounted)
		if err != nil || s == nil {
			t.Fatalf("%s: prepareGitSettings = %v, %v", name, s, err)
		}
		s.close()
		if _, err := os.Lstat(filepath.Join(dead.dir, ".git", "config")); err != nil {
			t.Fatalf("%s: the folder of a box that may run was removed: %v", name, err)
		}
		if got := savedSettings(t, repo); len(got) != 0 {
			t.Fatalf("%s: saved %q from a box that may run", name, got)
		}
	}

	next := prepared(t, repo)
	defer next.close()
	if _, err := os.Lstat(dead.dir); !os.IsNotExist(err) {
		t.Fatalf("the dead box's folder stayed: %v", err)
	}
	if _, err := os.Lstat(live.dir); err != nil {
		t.Fatalf("a running box's folder was removed: %v", err)
	}
	if got, want := savedSettings(t, repo), map[string][]string{"remote.dead.url": {"/dead"}}; !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Fatalf("saved settings = %q, want %q", got, want)
	}
	values := boxConfigList(t, next)
	if !slices.Equal(values["remote.dead.url"], []string{"/dead"}) || values["core.fsmonitor"] != nil || values["remote.live.url"] != nil {
		t.Fatalf("the next box's config = %q", values)
	}
	if target, err := os.Readlink(filepath.Join(next.dir, ".git", "hooks")); err != nil || target != repo+"/.git/hooks" {
		t.Fatalf("hooks in the next box = %q, %v, want the link to the project's", target, err)
	}
	if names := folderNames(t, filepath.Dir(next.dir)); len(names) != 6 { // two boxes: folder, lock and first config each
		t.Fatalf("the boxes folder holds %q", names)
	}
}

// The record is trusted for no more than a box is: a key or value that is not savable is not
// applied, however it got there.
func TestSavedGitSettingsAreCheckedWhenApplied(t *testing.T) {
	repo, _ := gitSettingsProject(t)
	root, err := gitSettingsRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	record, err := json.Marshal(savedGitSettings{Version: gitSettingsVersion, Repo: repo, Settings: map[string]savedGitSetting{
		"core.fsmonitor": {Values: []string{"/tmp/payload"}}, "remote.x.uploadpack": {Values: []string{"touch /tmp/ran"}},
		"remote.x.url": {Values: []string{"ext::sh"}}, "remote.kept.url": {Values: []string{"/kept"}},
		// Text that would end the value or start a section, were it not quoted.
		"remote.a\"] [core.url": {Values: []string{`q" \ # ; [core] fsmonitor = /tmp/payload`, " spaced "}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(savedGitSettingsPath(root), record, 0o600); err != nil {
		t.Fatal(err)
	}
	s := prepared(t, repo)
	defer s.close()
	values := boxConfigList(t, s)
	if !slices.Equal(values["remote.kept.url"], []string{"/kept"}) || values["core.fsmonitor"] != nil || values["remote.x.uploadpack"] != nil || values["remote.x.url"] != nil {
		t.Fatalf("the box's config = %q", values)
	}
	if got, want := values["remote.a\"] [core.url"], []string{`q" \ # ; [core] fsmonitor = /tmp/payload`, " spaced "}; !slices.Equal(got, want) {
		t.Fatalf("a value that needs quoting = %q, want %q", got, want)
	}
}

// A box chooses how many settings it writes. The record takes at most 256 keys and 64 KiB, a box
// that would take it past either saves nothing and leaves the record as it was, and a launch
// starts Git a fixed number of times however full the record is.
func TestSavedGitSettingsAreBounded(t *testing.T) {
	repo, _ := gitSettingsProject(t)
	started := countGit(t)
	remotes := func(prefix string, count int) string {
		var text strings.Builder
		for i := range count {
			fmt.Fprintf(&text, "[remote \"%s%d\"]\n\turl = /r/%d\n", prefix, i, i)
		}
		return text.String()
	}
	first := prepared(t, repo)
	boxWrites(t, first, remotes("a", 200))
	first.close()
	if got := len(savedSettings(t, repo)); got != 200 {
		t.Fatalf("saved %d keys, want 200", got)
	}
	record := readFile(t, savedGitSettingsPathFor(t, repo))
	for name, text := range map[string]string{
		"too many keys":  remotes("b", 57),
		"too many bytes": "[user]\n\tname = " + strings.Repeat("n", maxSavedGitBytes) + "\n",
		"a box alone":    remotes("c", 50000),
	} {
		s := prepared(t, repo)
		boxWrites(t, s, text)
		s.close()
		if got := readFile(t, savedGitSettingsPathFor(t, repo)); got != record {
			t.Fatalf("%s: the record changed (%d bytes, was %d)", name, len(got), len(record))
		}
	}
	// Up to the bound it is all saved, and the next box has every one.
	fill := prepared(t, repo)
	boxWrites(t, fill, remotes("b", 56))
	fill.close()
	if got := len(savedSettings(t, repo)); got != maxSavedGitKeys {
		t.Fatalf("saved %d keys, want %d", got, maxSavedGitKeys)
	}
	started()
	begin := time.Now()
	next := prepared(t, repo)
	launch := started()
	t.Logf("a launch with %d saved keys started Git %d times and took %s", maxSavedGitKeys, launch, time.Since(begin).Round(time.Millisecond))
	defer next.close()
	values := boxConfigList(t, next)
	for _, key := range []string{"remote.a0.url", "remote.a199.url", "remote.b55.url"} {
		if len(values[key]) != 1 {
			t.Fatalf("%s in the next box = %q", key, values[key])
		}
	}
	if launch > 4 {
		t.Fatalf("a launch with a full record started Git %d times, want at most 4", launch)
	}
	// A record past the bounds, however it got there, holds nothing.
	root := filepath.Dir(savedGitSettingsPathFor(t, repo))
	over := map[string]savedGitSetting{}
	for i := range maxSavedGitKeys + 1 {
		over[fmt.Sprintf("remote.o%d.url", i)] = savedGitSetting{Values: []string{"/o"}}
	}
	data, err := json.Marshal(savedGitSettings{Version: gitSettingsVersion, Repo: repo, Settings: over})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(savedGitSettingsPath(root), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadSavedGitSettings(root); got != nil {
		t.Fatalf("a record over the bounds was loaded: %d keys", len(got))
	}
}

func savedGitSettingsPathFor(t *testing.T, repo string) string {
	t.Helper()
	root, err := gitSettingsRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	return savedGitSettingsPath(root)
}

// A saved setting stands until a person changes that setting on the host. Then the host's value
// is what the next box gets, and the saved one is dropped.
func TestSavedGitSettingYieldsToAHostChange(t *testing.T) {
	repo, git := gitSettingsProject(t)
	first := prepared(t, repo)
	boxGitConfig(t, first, "--replace-all", "remote.origin.url", "/box/origin.git")
	boxGitConfig(t, first, "user.name", "Box")
	boxGitConfig(t, first, "--unset", "branch.main.merge")
	first.close()
	second := prepared(t, repo)
	values := boxConfigList(t, second)
	second.close()
	if !slices.Equal(values["remote.origin.url"], []string{"/box/origin.git"}) || !slices.Equal(values["user.name"], []string{"Box"}) || values["branch.main.merge"] != nil {
		t.Fatalf("the second box's config = %q", values)
	}
	git("remote", "set-url", "origin", "/host/new.git")
	git("config", "branch.main.merge", "refs/heads/trunk")
	third := prepared(t, repo)
	defer third.close()
	values = boxConfigList(t, third)
	if !slices.Equal(values["remote.origin.url"], []string{"/host/new.git"}) || !slices.Equal(values["branch.main.merge"], []string{"refs/heads/trunk"}) {
		t.Fatalf("after a change on the host the box's config = %q", values)
	}
	// What the host did not touch is still the box's.
	if !slices.Equal(values["user.name"], []string{"Box"}) {
		t.Fatalf("user.name = %q, want the saved one", values["user.name"])
	}
	if got, want := savedSettings(t, repo), map[string][]string{"user.name": {"Box"}}; !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Fatalf("the record = %q, want %q", got, want)
	}
}

// What a box or a stopped launch leaves cannot wedge later launches: a folder with no permissions
// is removed like any, and co:op's own old temporary files go too.
func TestGitSettingsLeftoversAreRemoved(t *testing.T) {
	repo, _ := gitSettingsProject(t)
	s := prepared(t, repo)
	locked := filepath.Join(s.dir, ".git", "locked", "deeper")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// A link to a folder outside: its permissions are not the box's to change.
	outside := t.TempDir()
	if err := os.Chmod(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(s.dir, "out")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{locked, filepath.Dir(locked), s.dir} {
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
	}
	boxes := filepath.Dir(s.dir)
	s.close()
	if left := folderNames(t, boxes); len(left) != 0 {
		t.Fatalf("the closed box left %q", left)
	}
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0o500 {
		t.Fatalf("a folder outside the box's = %v, %v", info, err)
	}
	root := filepath.Dir(boxes)
	old := time.Now().Add(-2 * time.Hour)
	for _, name := range []string{"read-old.config", "saved-old.json", "read-new.config", "saved-new.json", "saved.json"} {
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(name, "new") {
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	prepared(t, repo).close()
	names := folderNames(t, root)
	if slices.Contains(names, "read-old.config") || slices.Contains(names, "saved-old.json") {
		t.Fatalf("old temporary files stayed: %q", names)
	}
	for _, name := range []string{"read-new.config", "saved-new.json", "saved.json"} {
		if !slices.Contains(names, name) {
			t.Fatalf("%s was removed: %q", name, names)
		}
	}
}

// A box that can write a checkout with a real .git folder gets the private folder and the launcher,
// with or without agent homes. No other box does. The folder is gone when the run returns.
func TestRunGivesAWritableCheckoutItsGitSettings(t *testing.T) {
	for _, tc := range []struct {
		name          string
		gitDir, wants bool
		change        func(*RunSpec)
	}{
		{"a writable checkout", true, true, func(*RunSpec) {}},
		{"a read-only checkout", true, false, func(spec *RunSpec) { spec.RepoReadOnly = true }},
		{"a sign-in box", true, false, func(spec *RunSpec) { spec.Agent, spec.Homes, spec.Login = "codex", true, true }},
		{"no Git folder", false, false, func(*RunSpec) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(ServiceStateRootEnv, t.TempDir())
			repo, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if tc.gitDir {
				if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[core]\n\tbare = false\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
			recorder := filepath.Join(t.TempDir(), "runtime-args")
			spec := RunSpec{Image: "i", Repo: repo, Cmd: []string{"true"}, Batch: true, Quiet: true}
			tc.change(&spec)
			if code, err := Run(cfg, dockerRecorder(t, recorder), spec); err != nil || code != 0 {
				t.Fatalf("Run = (%d, %v), want success", code, err)
			}
			args := recordedRun(t, recorder)
			root, err := gitSettingsRoot(repo)
			if err != nil {
				t.Fatal(err)
			}
			boxes := filepath.Join(root, "boxes")
			if real, err := filepath.EvalSymlinks(boxes); err == nil {
				boxes = real
			}
			mount := slices.ContainsFunc(args, func(arg string) bool {
				return strings.HasPrefix(arg, "type=bind,source="+boxes+"/") && strings.HasSuffix(arg, ",target="+GitSettingsPath)
			})
			launcher := slices.ContainsFunc(args, func(arg string) bool { return strings.HasSuffix(arg, ":"+GitLauncherPath+":ro") })
			env := slices.Contains(args, "COOP_GIT_PROJECT="+repo+"/.git") && slices.Contains(args, "COOP_GIT_COMMON="+gitSettingsCommon) &&
				slices.Contains(args, "COOP_GIT_EXEC="+gitSettingsExec)
			if mount != tc.wants || launcher != tc.wants || env != tc.wants {
				t.Fatalf("mount %t, launcher %t, env %t, want all %t:\n%q", mount, launcher, env, tc.wants, args)
			}
			if tc.gitDir {
				if names := folderNames(t, filepath.Join(repo, ".git")); !slices.Equal(names, []string{"config"}) {
					t.Fatalf("the launch wrote in the project's .git: %q", names)
				}
			}
			if tc.wants {
				if left := folderNames(t, boxes); len(left) != 0 {
					t.Fatalf("the run left its box's folder: %q", left)
				}
			}
		})
	}
}

func TestGitLauncherShellcheck(t *testing.T) {
	sc, err := exec.LookPath("shellcheck")
	if err != nil {
		t.Skip("shellcheck not installed")
	}
	for name, body := range map[string]string{
		"project": GitLauncherScript(),
		"apple":   appleCheckoutGitScript(),
		"rebase":  rebaseGitScript("/a project's folder", strings.Repeat("a", 40), strings.Repeat("b", 40)),
	} {
		script := filepath.Join(t.TempDir(), "git")
		if err := os.WriteFile(script, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(sc, "--severity=warning", script).CombinedOutput(); err != nil {
			t.Errorf("shellcheck flagged the %s git launcher:\n%s", name, out)
		}
	}
}

func TestRebaseGitLauncher(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate only the reschedule. Use Git itself to inspect the real index
	// and files, and a distinctive exit status for the continuation.
	const reschedule = `#!/bin/sh
set -e
if [ "$SCENARIO" = unreadable ] && [ "$1" = status ]; then exit 2; fi
if [ "$1" != rebase ]; then exec "$GIT_PROGRAM" "$@"; fi
if [ "$2" = --continue ]; then exit 23; fi
"$GIT_PROGRAM" checkout -q --detach "$2"
dir=.git/rebase-merge
mkdir -p "$dir"
echo "$2" >"$dir/onto"
echo "$ORIGINAL" >"$dir/orig-head"
echo "pick $ORIGINAL fork" >"$dir/done"
cp "$dir/done" "$dir/git-rebase-todo"
case "$SCENARIO" in
	edited) echo changed >source ;;
	staged) echo changed >source; "$GIT_PROGRAM" add source ;;
	untracked) echo new >other ;;
	stopped) echo "$ORIGINAL" >"$dir/stopped-sha" ;;
	different) echo "pick $2 other" >"$dir/git-rebase-todo" ;;
	later) echo "pick $2 other" >>"$dir/done" ;;
	wrong-target) echo "$ORIGINAL" >"$dir/onto" ;;
esac
echo rescheduled
exit 1
`
	fake := t.TempDir()
	putHostFile(t, fake, "git", reschedule, 0755)
	for _, scenario := range []string{
		"clean", "edited", "staged", "untracked", "stopped", "different", "later",
		"wrong-target", "existing", "nested", "custom-index", "unreadable",
	} {
		t.Run(scenario, func(t *testing.T) {
			repo, git := gitrepo.New(t)
			putHostFile(t, repo, "source", "parent\n", 0644)
			git("add", "source")
			git("commit", "-qm", "parent")
			onto := forkspace.GitOut(repo, "rev-parse", "HEAD")
			git("commit", "--allow-empty", "-qm", "fork")
			head := forkspace.GitOut(repo, "rev-parse", "HEAD")
			root := repo
			switch scenario {
			case "existing":
				if err := os.Mkdir(filepath.Join(repo, ".git", "rebase-merge"), 0755); err != nil {
					t.Fatal(err)
				}
			case "nested":
				root = filepath.Dir(repo)
			}
			bin := t.TempDir()
			putHostFile(t, bin, "git", rebaseGitScript(root, head, onto), 0755)
			cmd := exec.Command(filepath.Join(bin, "git"), "rebase", onto)
			cmd.Dir = repo
			cmd.Env = append(gitrepo.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
				"PATH="+fake+":"+os.Getenv("PATH"), "GIT_PROGRAM="+gitPath, "ORIGINAL="+head, "SCENARIO="+scenario)
			if scenario == "custom-index" {
				cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+filepath.Join(repo, ".git", "index"))
			}
			want := 1
			if scenario == "clean" {
				want = 23
			}
			out, err := cmd.CombinedOutput()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want || !strings.Contains(string(out), "rescheduled") {
				t.Fatalf("rebase = %v, want exit %d: %s", err, want, out)
			}
		})
	}
}

func TestAppleCheckoutGitLauncher(t *testing.T) {
	script := filepath.Join(t.TempDir(), "git")
	fake := t.TempDir()
	if err := os.WriteFile(script, []byte(appleCheckoutGitScript()), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fake, "git"), []byte(fakeGit+"cat\n"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args    []string
		refresh int
	}{
		{[]string{"status"}, 0},
		{[]string{"sparse-checkout", "list"}, 0},
		{[]string{"log", "sparse-checkout", "set"}, 0},
		{[]string{"rebase", "--continue"}, 0},
		{[]string{"rebase", "--abort"}, 2},
		{[]string{"sparse-checkout", "set", "--stdin"}, 1},
	} {
		file := filepath.Join(t.TempDir(), "calls")
		options := []string{"-C", "a b", "-c", "test.value=sparse-checkout"}
		args := append(slices.Clone(options), tc.args...)
		cmd := exec.Command(script, args...)
		cmd.Env = []string{"PATH=" + fake + ":" + os.Getenv("PATH"), "FAKE_CALLS=" + file}
		cmd.Stdin = strings.NewReader("src\n")
		got, err := cmd.CombinedOutput()
		if err != nil || string(got) != "unset\x00unset\x00"+strings.Join(args, "\x00")+"\x00src\n" {
			t.Fatalf("Git %q: %q %v", args, got, err)
		}
		want := "\x01" + strings.Join(args, " ") + "\n"
		for range tc.refresh {
			want = "\x01" + strings.Join(options, " ") + " update-index -q --unmerged --ignore-submodules --refresh\n" + want
		}
		if data, err := os.ReadFile(file); err != nil || string(data) != want {
			t.Errorf("calls %q, want %q: %v", data, want, err)
		}
	}
}

// launcherBin writes the launcher as `git` in a folder of its own and returns that folder.
func launcherBin(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(GitLauncherScript()), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// The fake Git records every time it is started, so a test can count the programs a call costs.
// It answers the launcher's questions from the test's variables, and for any other call prints
// GIT_COMMON_DIR, GIT_EXEC_PATH and each argument, NUL-separated.
const fakeGit = `#!/bin/sh
printf '\001%s\n' "$*" >>"$FAKE_CALLS"
case "$*" in
*"rev-parse --path-format=absolute --git-common-dir")
	printf '%s\0' "$@" >"$FAKE_ASKED"
	[ -z "$FAKE_FAILS" ] || exit 128
	printf '%s\n' "$FAKE_COMMON"
	exit 0
	;;
*"config --get alias."*)
	[ -n "$FAKE_ALIAS" ] || exit 1
	printf '%s\n' "$FAKE_ALIAS"
	exit 0
	;;
--exec-path)
	printf '%s\n' "$FAKE_CORE"
	exit 0
	;;
esac
printf '%s\0' "${GIT_COMMON_DIR-unset}" "${GIT_EXEC_PATH-unset}" "$@"
`

func TestGitLauncherPicksTheProjectOnly(t *testing.T) {
	launcher := launcherBin(t)
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "git"), []byte(fakeGit), 0o755); err != nil {
		t.Fatal(err)
	}
	// A second name for the launcher, and its folder twice on PATH: it must still find the fake.
	alias := t.TempDir()
	if err := os.Symlink(filepath.Join(launcher, "git"), filepath.Join(alias, "git")); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	at := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	project, private := at("work", ".git"), at("private", ".git")
	for _, dir := range []string{
		at("work", ".git", "objects"), at("work", ".git", "refs"), at("work", ".git", "worktrees", "wt"), at("work", ".git", "modules", "lib", "objects"),
		at("work", "sub", "dir"), at("work", "lib"), private, at("other", ".git"), at("other", "deep"), at("bare.git", "objects"), at("plain"),
		at("wt"), at("work", "nested", ".git"), at("work", "junk", ".git"), at("work", "junk", "below"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, body := range map[string]string{
		at("work", ".git", "HEAD"): "ref: refs/heads/main\n", at("other", ".git", "HEAD"): "ref: refs/heads/main\n",
		at("private", ".git", "config"): "[core]\n\tbare = false\n",
		at("bare.git", "HEAD"):          "ref: refs/heads/main\n", at("work", "nested", ".git", "HEAD"): "ref: refs/heads/main\n",
		// A linked worktree of the project, and a submodule of it.
		at("work", ".git", "worktrees", "wt", "HEAD"): "ref: refs/heads/wt\n", at("work", ".git", "worktrees", "wt", "commondir"): "../..\n",
		at("wt", ".git"): "gitdir: " + project + "/worktrees/wt\n",
		at("work", ".git", "modules", "lib", "HEAD"): "ref: refs/heads/main\n", at("work", "lib", ".git"): "gitdir: ../.git/modules/lib\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Links: the project by another name, and a folder of another repository reached from inside
	// the project, where the path alone says "project".
	for link, target := range map[string]string{at("linked"): at("work"), at("work", "vendor"): at("other", "deep")} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	box := []string{"COOP_GIT_PROJECT=" + project, "COOP_GIT_COMMON=" + private}
	awkward := []string{"commit", "-m", "two words\nand a line", "", "--", "-x", "a b", "*"}
	probe := []string{"rev-parse", "--path-format=absolute", "--git-common-dir"}
	type launch struct {
		name       string
		dir        string
		env, args  []string
		wantCommon string
		calls      int      // how many times Git is started, the final one included
		wantAsked  []string // nil: Git is not asked for the common folder
		wantArgs   []string // nil: the arguments as given
	}
	cases := []launch{
		// Decided with the shell's own tests: Git is started once, to do the work.
		{"the project's root", at("work"), nil, awkward, private, 1, nil, nil},
		{"below the project's root", at("work", "sub", "dir"), nil, awkward, private, 1, nil, nil},
		{"the project by another name", at("linked", "sub"), nil, awkward, private, 1, nil, nil},
		{"inside the project's Git folder", at("work", ".git", "refs"), nil, awkward, private, 1, nil, nil},
		{"a linked worktree of the project", at("wt"), nil, awkward, private, 1, nil, nil},
		{"another repository", at("other", "deep"), nil, awkward, "unset", 1, nil, nil},
		{"a repository nested in the project", at("work", "nested"), nil, awkward, "unset", 1, nil, nil},
		{"a submodule of the project", at("work", "lib"), nil, awkward, "unset", 1, nil, nil},
		{"a repository with no work tree", at("bare.git"), nil, awkward, "unset", 1, nil, nil},
		{"no repository", at("plain"), nil, awkward, "unset", 1, nil, nil},
		{"-C into the project", at("plain"), nil, []string{"--no-pager", "-C", at("work"), "-C", "sub", "-c", "a=b c", "status", "-C", "kept"}, private, 1, nil, nil},
		{"-C out of the project", at("work"), nil, []string{"-C", "../other", "status"}, "unset", 1, nil, nil},
		{"--git-dir of the project", at("plain"), nil, []string{"--git-dir=" + project, "--work-tree", at("work"), "status"}, private, 1, nil, nil},
		{"--git-dir of another repository", at("work"), nil, []string{"--git-dir", at("other", ".git"), "status"}, "unset", 1, nil, nil},
		{"GIT_DIR of the project", at("plain"), []string{"GIT_DIR=" + project}, awkward, private, 1, nil, nil},
		{"GIT_DIR of a worktree of the project", at("plain"), []string{"GIT_DIR=" + project + "/worktrees/wt"}, awkward, private, 1, nil, nil},
		{"GIT_DIR of another repository", at("work"), []string{"GIT_DIR=" + at("other", ".git")}, awkward, "unset", 1, nil, nil},
		{"--bare", at("bare.git"), nil, []string{"--bare", "log"}, "unset", 1, nil, nil},
		// A Git this launcher started runs this command: the folder it set is not trusted.
		{"inherited, in another repository", at("other"), []string{"GIT_COMMON_DIR=" + private}, awkward, "unset", 1, nil, nil},
		{"inherited, with -C to another repository", at("work"), []string{"GIT_COMMON_DIR=" + private}, []string{"-C", at("other"), "commit"}, "unset", 1, nil, nil},
		{"inherited, in no repository", at("plain"), []string{"GIT_COMMON_DIR=" + private}, []string{"init", "new"}, "unset", 1, nil, nil},
		{"inherited, in the project", at("work"), []string{"GIT_COMMON_DIR=" + private}, awkward, private, 1, nil, nil},
		// The caller's own choice is left alone.
		{"GIT_COMMON_DIR the caller set", at("work"), []string{"GIT_COMMON_DIR=" + at("other", ".git")}, awkward, at("other", ".git"), 1, nil, nil},
		// A box whose folder was removed keeps a Git that works on the project.
		{"the private folder is gone", at("work"), []string{"COOP_GIT_COMMON=" + at("gone", ".git")}, awkward, "unset", 1, nil, nil},
		{"the private folder is gone, inherited", at("work"), []string{"COOP_GIT_COMMON=" + at("gone", ".git"), "GIT_COMMON_DIR=" + at("gone", ".git")}, awkward, "unset", 1, nil, nil},
		{"no private folder", at("work"), []string{"COOP_GIT_COMMON="}, awkward, "unset", 1, nil, nil},
		{"no project", at("work"), []string{"COOP_GIT_PROJECT="}, awkward, "unset", 1, nil, nil},
		// Commands that make or serve another repository, named in their arguments.
		{"clone", at("work"), nil, []string{"-c", "a=b", "clone", "url", "dir"}, "unset", 1, nil, nil},
		{"init", at("work"), nil, []string{"init", "dir"}, "unset", 1, nil, nil},
		{"reinit", at("work"), nil, []string{"init", "-q"}, private, 1, nil, nil},
		{"options after root", at("work"), nil, []string{"init", ".", "-q"}, private, 1, nil, nil},
		{"options after child", at("work"), nil, []string{"init", "sub", "-q"}, "unset", 1, nil, nil},
		{"init explicit target", at("plain"), nil, []string{"init", "-b", "topic", "--", at("work")}, private, 1, nil, nil},
		{"init other", at("work"), nil, []string{"init", "-q", at("other")}, "unset", 1, nil, nil},
		{"init bare", at("work"), nil, []string{"init", "--bare"}, "unset", 1, nil, nil},
		{"upload-pack", at("work"), nil, []string{"upload-pack", at("other")}, "unset", 1, nil, nil},
		{"version", at("work"), nil, []string{"--version"}, "unset", 1, nil, nil},
		{"no command", at("work"), nil, []string{"-C", "sub"}, "unset", 1, nil, nil},
		{"an option missing its value", at("work"), nil, []string{"-C"}, "unset", 1, nil, nil},
		// A word that is not Git's own may be an alias: one lookup, then it is that command.
		// The alias goes along, because the config it may be saved in does not.
		{"an alias for clone", at("work"), []string{"FAKE_ALIAS=clone --depth 1"}, []string{"cl", "url"}, "unset", 2, nil,
			[]string{"-c", "alias.cl=clone --depth 1", "cl", "url"}},
		{"an alias for a shell command", at("work"), []string{"FAKE_ALIAS=!git clone url"}, []string{"cl"}, private, 2, nil, nil},
		{"an alias for an ordinary command", at("work"), []string{"FAKE_ALIAS=status --short"}, []string{"st"}, private, 2, nil, nil},
		{"a word that is no alias", at("work"), nil, []string{"frobnicate"}, private, 2, nil, nil},
		{"an alias outside the project is not looked up", at("other"), []string{"FAKE_ALIAS=clone"}, []string{"cl"}, "unset", 1, nil, nil},
		// Only Git can say: it is asked, with the options that choose the repository.
		{"a link into another repository", at("work", "vendor"), []string{"FAKE_COMMON=" + at("other", ".git")}, awkward, "unset", 2, probe, nil},
		{"a .git that is no repository, Git says the project", at("work", "junk", "below"), []string{"FAKE_COMMON=" + project}, awkward, private, 2, probe, nil},
		{"a ceiling is set", at("work"), []string{"GIT_CEILING_DIRECTORIES=" + root, "FAKE_COMMON=" + project}, []string{"-C", "sub", "-c", "a=b", "--no-pager", "status"}, private, 2,
			append([]string{"-C", "sub", "-c", "a=b"}, probe...), nil},
		{"Git cannot say", at("work", "vendor"), []string{"FAKE_COMMON=" + project, "FAKE_FAILS=1"}, awkward, "unset", 2, probe, nil},
		{"an answer that is no path", at("work", "vendor"), []string{"FAKE_COMMON=--git-common-dir"}, awkward, "unset", 2, probe, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scratch := t.TempDir()
			asked, calls := filepath.Join(scratch, "asked"), filepath.Join(scratch, "calls")
			cmd := exec.Command(filepath.Join(alias, "git"), tc.args...)
			cmd.Dir = tc.dir
			// The fake stands in for Git here. The pins are for a real one, should PATH ever reach it.
			cmd.Env = append([]string{"PATH=" + alias + ":" + launcher + ":" + launcher + "::" + fake + ":/usr/bin:/bin",
				"FAKE_ASKED=" + asked, "FAKE_CALLS=" + calls, "PWD=" + tc.dir,
				"GIT_CONFIG_GLOBAL=" + filepath.Join(root, "noglobal"), "GIT_CONFIG_SYSTEM=" + filepath.Join(root, "nosystem")}, box...)
			cmd.Env = append(cmd.Env, tc.env...)
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("launcher: %v\n%s", err, out)
			}
			got := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
			if got[0] != tc.wantCommon {
				t.Errorf("GIT_COMMON_DIR = %q, want %q", got[0], tc.wantCommon)
			}
			wantArgs := tc.wantArgs
			if wantArgs == nil {
				wantArgs = tc.args
			}
			if !slices.Equal(got[2:], wantArgs) {
				t.Errorf("arguments = %q, want %q", got[2:], wantArgs)
			}
			if started := strings.Count(readFile(t, calls), "\x01"); started != tc.calls {
				t.Errorf("Git was started %d times, want %d:\n%s", started, tc.calls, readFile(t, calls))
			}
			var gotAsked []string
			if data, err := os.ReadFile(asked); err == nil {
				gotAsked = strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
			}
			if !slices.Equal(gotAsked, tc.wantAsked) {
				t.Errorf("asked Git with %q, want %q", gotAsked, tc.wantAsked)
			}
		})
	}

	// Git LFS reaches its folder in the project through a link and cannot make it there, so the
	// launcher makes it: for "git lfs", and for any command in a checkout that uses the LFS filter
	// where Git LFS is installed. A launch makes nothing in the project's Git folder.
	lfsBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(lfsBin, "git-lfs"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	lfs := func(path string, args ...string) bool {
		t.Helper()
		scratch := t.TempDir()
		cmd := exec.Command(filepath.Join(launcher, "git"), args...)
		cmd.Dir = at("work", "sub")
		cmd.Env = append([]string{"PATH=" + path, "FAKE_ASKED=" + filepath.Join(scratch, "asked"), "FAKE_CALLS=" + filepath.Join(scratch, "calls"), "PWD=" + cmd.Dir,
			"GIT_CONFIG_GLOBAL=" + filepath.Join(root, "noglobal"), "GIT_CONFIG_SYSTEM=" + filepath.Join(root, "nosystem")}, box...)
		if out, err := cmd.Output(); err != nil {
			t.Fatalf("launcher: %v\n%s", err, out)
		}
		if started := strings.Count(readFile(t, filepath.Join(scratch, "calls")), "\x01"); started != 1 {
			t.Fatalf("git %v started Git %d times, want 1", args, started)
		}
		_, err := os.Stat(at("work", ".git", "lfs"))
		return err == nil
	}
	// The runner may have git-lfs in /usr/bin. Give the launcher just mkdir.
	mkdir, err := exec.LookPath("mkdir")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(mkdir, filepath.Join(fake, "mkdir")); err != nil {
		t.Fatal(err)
	}
	without := launcher + ":" + fake
	with := without + ":" + lfsBin
	if lfs(with, "status") {
		t.Fatal("the LFS folder was made in a checkout that does not use Git LFS")
	}
	if err := os.WriteFile(at("work", ".gitattributes"), []byte("*.txt text\n*.bin filter=lfs diff=lfs -text"), 0o644); err != nil {
		t.Fatal(err)
	}
	if lfs(without, "status") {
		t.Fatal("the LFS folder was made where Git LFS is not installed")
	}
	if !lfs(with, "status") {
		t.Fatal("the LFS folder was not made for a checkout that uses Git LFS")
	}
	if err := os.Remove(at("work", ".git", "lfs")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(at("work", ".gitattributes")); err != nil {
		t.Fatal(err)
	}
	if !lfs(without, "lfs", "track", "*.bin") {
		t.Fatal("the LFS folder was not made for git lfs")
	}

	// The exec folder: filled once with links to Git's own programs around the launcher, and
	// given to Git, so that what Git starts comes back to the launcher.
	core, programs := at("core"), at("private", "exec")
	for _, dir := range []string{core, programs} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"git", "git-remote-https", "git-sh-setup"} {
		if err := os.WriteFile(filepath.Join(core, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(launcher, "git"), filepath.Join(programs, "git")); err != nil {
		t.Fatal(err)
	}
	run := func(extra ...string) ([]string, int) {
		t.Helper()
		calls := filepath.Join(t.TempDir(), "calls")
		cmd := exec.Command(filepath.Join(launcher, "git"), "status")
		cmd.Dir = at("work")
		cmd.Env = append(append([]string{"PATH=" + launcher + ":" + fake + ":/usr/bin:/bin", "FAKE_CALLS=" + calls, "FAKE_CORE=" + core,
			"FAKE_ASKED=" + calls + ".asked", "PWD=" + at("work"), "COOP_GIT_EXEC=" + programs,
			"GIT_CONFIG_GLOBAL=" + filepath.Join(root, "noglobal"), "GIT_CONFIG_SYSTEM=" + filepath.Join(root, "nosystem")}, box...), extra...)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("launcher: %v\n%s", err, out)
		}
		return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"), strings.Count(readFile(t, calls), "\x01")
	}
	if got, started := run(); got[1] != programs || started != 2 {
		t.Fatalf("first call: GIT_EXEC_PATH = %q with %d starts, want %q with 2", got[1], started, programs)
	}
	for name, want := range map[string]string{"git": filepath.Join(launcher, "git"), "git-remote-https": filepath.Join(core, "git-remote-https"), "git-sh-setup": filepath.Join(core, "git-sh-setup")} {
		if target, err := os.Readlink(filepath.Join(programs, name)); err != nil || target != want {
			t.Errorf("exec/%s = %q, %v, want %q", name, target, err, want)
		}
	}
	if got, started := run(); got[1] != programs || started != 1 {
		t.Fatalf("second call: GIT_EXEC_PATH = %q with %d starts, want %q with 1", got[1], started, programs)
	}
	// An exec path the caller chose stays.
	if got, started := run("GIT_EXEC_PATH=" + core); got[1] != core || started != 1 {
		t.Fatalf("the caller's exec path: GIT_EXEC_PATH = %q with %d starts", got[1], started)
	}
}

// The launcher with the real Git, on a folder built as a launch builds it: commands that save a
// setting work as they do outside a box, the project's own config never changes, no other
// repository is touched, and the next box has what this one saved.
func TestGitLauncherWithRealGit(t *testing.T) {
	repo, host := gitSettingsProject(t)
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	launcher := launcherBin(t)
	base := append(gitrepo.Environ(),
		"PATH="+launcher+":"+filepath.Dir(realGit)+":"+os.Getenv("PATH"),
		"GIT_CONFIG_GLOBAL="+filepath.Join(scratch, "global.gitconfig"),
		"GIT_CONFIG_SYSTEM="+filepath.Join(scratch, "nosystem"),
		"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=maintenance.auto", "GIT_CONFIG_VALUE_0=false",
		"GIT_CONFIG_KEY_1=protocol.file.allow", "GIT_CONFIG_VALUE_1=always",
		"HOOK_OUT="+scratch)
	// Fixtures: a bare remote with the project's history, a submodule's remote and another repository.
	plain := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command(realGit, args...)
		cmd.Dir, cmd.Env = dir, base
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	origin, library, other := filepath.Join(scratch, "origin.git"), filepath.Join(scratch, "library"), filepath.Join(scratch, "other")
	plain(scratch, "init", "-q", "--bare", origin)
	for _, dir := range []string{library, other} {
		plain(scratch, "init", "-q", dir)
		plain(dir, "-c", "user.name=T", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "base")
	}
	host("remote", "set-url", "origin", origin)
	host("push", "-q", "origin", "main")
	host("fetch", "-q", "origin")
	host("config", "host.key", "from the host")
	// A hook that works in a repository of its own, as a test suite run from a hook does. Git
	// gives the hook of a linked worktree that worktree's GIT_DIR, and then every Git command in
	// the hook is for that repository, in a box or not. So the hook does nothing there.
	hook := "#!/bin/sh\n[ -z \"$GIT_DIR\" ] || exit 0\n[ -z \"$HOOK_RAN\" ] || { echo again >>\"$HOOK_OUT/again\"; exit 0; }\nexport HOOK_RAN=1\ncommand -v git >\"$HOOK_OUT/which\"\ngit init -q \"$HOOK_OUT/hook-repo\" || exit 1\n" +
		"git -C \"$HOOK_OUT/hook-repo\" -c user.name=H -c user.email=h@h commit -q --allow-empty -m hook || exit 1\n" +
		"git -C \"$HOOK_OUT/hook-repo\" for-each-ref --format='%(refname)' >\"$HOOK_OUT/hook-refs\"\n"
	if err := os.MkdirAll(filepath.Join(repo, ".git", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "hooks", "post-commit"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	hostConfig := readFile(t, filepath.Join(repo, ".git", "config"))

	// start builds a box's folder and returns Git as the box runs it.
	start := func() (*gitSettings, func(dir string, args ...string) string, func(dir string, args ...string) (string, error)) {
		s := prepared(t, repo)
		// In a box the launcher is at GitLauncherPath, which this host does not have.
		link := filepath.Join(s.dir, "exec", "git")
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(launcher, "git"), link); err != nil {
			t.Fatal(err)
		}
		env := append(slices.Clone(base), "COOP_GIT_PROJECT="+repo+"/.git", "COOP_GIT_COMMON="+filepath.Join(s.dir, ".git"), "COOP_GIT_EXEC="+filepath.Join(s.dir, "exec"))
		try := func(dir string, args ...string) (string, error) {
			cmd := exec.Command(filepath.Join(launcher, "git"), args...)
			cmd.Dir, cmd.Env = dir, env
			out, err := cmd.CombinedOutput()
			return strings.TrimSpace(string(out)), err
		}
		return s, func(dir string, args ...string) string {
			t.Helper()
			out, err := try(dir, args...)
			if err != nil {
				t.Fatalf("box git %v in %s: %v\n%s", args, dir, err, out)
			}
			return out
		}, try
	}
	first, box, try := start()

	// Settings: the project's are there as its own, and can be read, changed and removed.
	if got := box(repo, "config", "--local", "--get", "host.key"); got != "from the host" {
		t.Fatalf("host.key in the box = %q", got)
	}
	box(repo, "config", "--unset", "host.key")
	if out, err := try(repo, "config", "--get", "host.key"); err == nil {
		t.Fatalf("host.key after --unset = %q", out)
	}
	box(repo, "config", "foo.bar", "v")
	box(repo, "remote", "add", "up", library)
	moved := filepath.Join(scratch, "moved.git")
	if err := os.Rename(origin, moved); err != nil {
		t.Fatal(err)
	}
	box(repo, "remote", "set-url", "origin", moved)
	if got := box(repo, "remote", "get-url", "--all", "origin"); got != moved {
		t.Fatalf("origin's URLs after set-url = %q, want the one", got)
	}
	box(repo, "remote", "rename", "up", "lib")
	if got := box(repo, "remote"); got != "lib\norigin" {
		t.Fatalf("remotes after a rename = %q", got)
	}
	box(repo, "checkout", "-q", "-b", "topic", "origin/main")
	if got := box(repo, "rev-parse", "--abbrev-ref", "topic@{upstream}"); got != "origin/main" {
		t.Fatalf("topic's upstream = %q", got)
	}
	box(repo, "commit", "-q", "--allow-empty", "-m", "box commit")
	box(repo, "push", "-q", "-u", "origin", "topic")
	if got := box(repo, "rev-parse", "--abbrev-ref", "topic@{upstream}"); got != "origin/topic" {
		t.Fatalf("topic's upstream after push -u = %q", got)
	}
	box(repo, "switch", "-q", "-c", "side")
	box(repo, "branch", "-u", "origin/main")
	box(repo, "gc", "-q")

	// The hook ran Git through the launcher, and its repository is its own.
	if got := readFile(t, filepath.Join(scratch, "which")); strings.TrimSpace(got) != filepath.Join(first.dir, "exec", "git") {
		t.Fatalf("git in a hook = %q, want the launcher in the exec folder", got)
	}
	if got := strings.Fields(readFile(t, filepath.Join(scratch, "hook-refs"))); len(got) != 1 || !strings.HasPrefix(got[0], "refs/heads/") || got[0] == "refs/heads/topic" {
		t.Fatalf("the hook's repository has the refs %q, want its one branch", got)
	}
	if _, err := os.Lstat(filepath.Join(scratch, "again")); !os.IsNotExist(err) {
		t.Fatalf("the hook's commit ran the project's hook: %v", err)
	}
	if _, err := os.Stat(filepath.Join(scratch, "hook-repo", ".git", "objects")); err != nil {
		t.Fatalf("the hook's repository has no objects of its own: %v", err)
	}
	// An alias that runs a shell command, and a command Git runs for each rebased commit.
	box(repo, "config", "alias.elsewhere", "!git -C "+other+" rev-parse --path-format=absolute --git-common-dir")
	if got := box(repo, "elsewhere"); got != other+"/.git" {
		t.Fatalf("another repository's common folder, from an alias = %q", got)
	}
	box(repo, "config", "alias.newrepo", "!git init -q "+filepath.Join(scratch, "from-alias"))
	box(repo, "newrepo")
	box(repo, "config", "alias.cl", "clone -q")
	box(repo, "cl", library, filepath.Join(scratch, "from-clone-alias"))
	box(repo, "init", "-q", filepath.Join(scratch, "from-init"))
	for _, name := range []string{"from-alias", "from-clone-alias", "from-init"} {
		for _, entry := range []string{"objects", "refs", "config"} {
			if _, err := os.Stat(filepath.Join(scratch, name, ".git", entry)); err != nil {
				t.Fatalf("a repository made in the box (%s) lacks %s: %v", name, entry, err)
			}
		}
	}
	// Another repository, named from inside the project.
	if got := box(repo, "-C", other, "rev-parse", "--path-format=absolute", "--git-common-dir"); got != other+"/.git" {
		t.Fatalf("another repository's common folder = %q", got)
	}
	box(repo, "-C", other, "config", "box.elsewhere", "yes")
	if got := readFile(t, filepath.Join(other, ".git", "config")); !strings.Contains(got, "elsewhere = yes") {
		t.Fatalf("another repository's config:\n%s", got)
	}

	// A worktree a box adds, through an alias, works in the box and on the host.
	box(repo, "config", "alias.wt", "worktree")
	worktree := filepath.Join(scratch, "worktree")
	box(repo, "wt", "add", "-q", worktree, "-b", "in-worktree")
	if got, want := readFile(t, filepath.Join(worktree, ".git")), "gitdir: "+repo+"/.git/worktrees/worktree\n"; got != want {
		t.Fatalf("the worktree's .git file = %q, want %q", got, want)
	}
	box(repo, "-C", worktree, "commit", "-q", "--allow-empty", "-m", "worktree commit")
	// The two commands that print where the common folder is name the project, as outside a box,
	// from the project, from a folder below it and from a linked worktree.
	private := filepath.Join(first.dir, ".git")
	if err := os.MkdirAll(filepath.Join(repo, "below"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{repo, filepath.Join(repo, "below"), worktree} {
		for _, args := range [][]string{{"rev-parse", "--git-common-dir"}, {"rev-parse", "--path-format=absolute", "--git-common-dir"}} {
			if got := box(dir, args...); got != repo+"/.git" {
				t.Fatalf("git %v in %s = %q, want the project's Git folder", args, dir, got)
			}
		}
	}
	if got := box(repo, "rev-parse", "--git-common-dir", "--show-toplevel", "HEAD"); !strings.HasPrefix(got, repo+"/.git\n"+repo+"\n") {
		t.Fatalf("rev-parse with other answers = %q", got)
	}
	if got := box(repo, "worktree", "list"); !strings.HasPrefix(got, repo+" ") || strings.Contains(got, first.dir) {
		t.Fatalf("worktree list = %q", got)
	}
	if got := box(worktree, "wt", "list", "--porcelain"); !strings.HasPrefix(got, "worktree "+repo+"\n") || strings.Contains(got, first.dir) {
		t.Fatalf("worktree list --porcelain = %q", got)
	}
	// Entries that end in a NUL are left as Git wrote them.
	if got := box(repo, "worktree", "list", "--porcelain", "-z"); !strings.HasPrefix(got, "worktree "+first.dir+"\x00") {
		t.Fatalf("worktree list -z = %q", got)
	}
	// Git's exit status and its errors come through.
	if out, err := try(repo, "rev-parse", "--git-common-dir", "--verify", "no-such-ref"); err == nil || !strings.Contains(out, "fatal:") || !strings.Contains(out, repo+"/.git") {
		t.Fatalf("a failing rev-parse = %q, %v", out, err)
	} else if exit := (&exec.ExitError{}); !errors.As(err, &exit) || exit.ExitCode() != 128 {
		t.Fatalf("a failing rev-parse exited with %v, want Git's 128", err)
	}
	if _, err := try(repo, "worktree", "list", "--no-such-option"); err == nil {
		t.Fatal("a failing worktree list exited 0")
	}
	// The path they print works as a Git folder: a setting saved through it is the box's.
	box(scratch, "--git-dir="+box(repo, "rev-parse", "--git-common-dir"), "config", "through.gitdir", "yes")
	if got := readFile(t, filepath.Join(private, "config")); !strings.Contains(got, "gitdir = yes") {
		t.Fatalf("a setting saved through --git-dir is not in the box's config:\n%s", got)
	}
	box(worktree, "config", "branch.in-worktree.remote", "origin")
	host("-C", worktree, "status", "--porcelain")
	if got := box(repo, "worktree", "list", "--porcelain"); !strings.Contains(got, "worktree "+worktree+"\n") {
		t.Fatalf("worktree list in the box:\n%s", got)
	}
	box(repo, "worktree", "remove", worktree)

	// A submodule: cloned into the project's Git folder, with pointers the host can follow.
	box(repo, "submodule", "add", "-q", library, "sub")
	box(repo, "submodule", "init")
	box(repo, "submodule", "update")
	if got := readFile(t, filepath.Join(repo, "sub", ".git")); got != "gitdir: ../.git/modules/sub\n" {
		t.Fatalf("the submodule's .git file = %q", got)
	}
	if got := box(repo, "config", "submodule.sub.url"); got != library {
		t.Fatalf("submodule.sub.url in the box = %q", got)
	}
	host("-C", "sub", "rev-parse", "--verify", "-q", "HEAD")

	// Recorded conflict resolutions go to the project's Git folder, through a link to nothing.
	box(repo, "config", "rerere.enabled", "true")
	if err := os.WriteFile(filepath.Join(repo, "file.txt"), []byte("ours\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	box(repo, "add", "file.txt")
	box(repo, "commit", "-q", "-m", "ours")
	box(repo, "switch", "-q", "-c", "theirs", "HEAD~1")
	if err := os.WriteFile(filepath.Join(repo, "file.txt"), []byte("theirs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	box(repo, "add", "file.txt")
	box(repo, "commit", "-q", "-m", "theirs")
	if out, err := try(repo, "merge", "-q", "side"); err == nil {
		t.Fatalf("the merge did not conflict:\n%s", out)
	}
	if entries, err := os.ReadDir(filepath.Join(repo, ".git", "rr-cache")); err != nil || len(entries) == 0 {
		t.Fatalf("the project's rr-cache = %v, %v, want the recorded conflict", entries, err)
	}
	box(repo, "merge", "--abort")
	box(repo, "switch", "-q", "main")

	// What a box could leave for a later one to run, and a folder where a link was.
	box(repo, "config", "remote.lib.uploadpack", "touch "+filepath.Join(scratch, "ran"))
	box(repo, "config", "core.fsmonitor", filepath.Join(scratch, "payload"))
	box(repo, "config", "alias.x", "!touch "+filepath.Join(scratch, "ran"))
	hooks := filepath.Join(first.dir, ".git", "hooks")
	if err := os.Remove(hooks); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(hooks, 0o755); err != nil {
		t.Fatal(err)
	}

	// The host: its config is what it was, and its Git runs nothing of the box's.
	if got := readFile(t, filepath.Join(repo, ".git", "config")); got != hostConfig {
		t.Fatalf("the project's config changed:\n%s\nwas:\n%s", got, hostConfig)
	}
	host("status", "--porcelain")
	host("merge-base", "--is-ancestor", "topic", "side")
	if _, err := os.Lstat(filepath.Join(scratch, "ran")); !os.IsNotExist(err) {
		t.Fatalf("host Git ran the box's command: %v", err)
	}
	first.close()
	// A box that outlives its folder keeps a Git that works, on the project as it is.
	if got := box(repo, "rev-parse", "--path-format=absolute", "--git-common-dir"); got != repo+"/.git" {
		t.Fatalf("the common folder once the box's folder is gone = %q", got)
	}
	box(repo, "status", "--porcelain")
	box(repo, "log", "--oneline", "-1")

	// The next box has the remotes and the upstreams, and none of the rest.
	second, box, try := start()
	defer second.close()
	if got := box(repo, "remote", "get-url", "--all", "origin"); got != moved {
		t.Fatalf("origin in the next box = %q", got)
	}
	if got := box(repo, "remote", "get-url", "lib"); got != library {
		t.Fatalf("the renamed remote in the next box = %q", got)
	}
	for branch, upstream := range map[string]string{"topic": "origin/topic", "side": "origin/main"} {
		if got := box(repo, "rev-parse", "--abbrev-ref", branch+"@{upstream}"); got != upstream {
			t.Fatalf("%s's upstream in the next box = %q, want %q", branch, got, upstream)
		}
	}
	if got := box(repo, "config", "submodule.sub.url"); got != library {
		t.Fatalf("submodule.sub.url in the next box = %q", got)
	}
	for _, key := range []string{"remote.lib.uploadpack", "core.fsmonitor", "alias.x", "alias.elsewhere", "foo.bar", "rerere.enabled"} {
		if out, err := try(repo, "config", "--get", key); err == nil {
			t.Errorf("%s reached the next box: %q", key, out)
		}
	}
	// Not saved, so the project's own value is back.
	if got := box(repo, "config", "host.key"); got != "from the host" {
		t.Errorf("host.key in the next box = %q", got)
	}
	if target, err := os.Readlink(filepath.Join(second.dir, ".git", "hooks")); err != nil || target != repo+"/.git/hooks" {
		t.Fatalf("hooks in the next box = %q, %v, want the link to the project's", target, err)
	}
}

func TestGitSettingsKeepConcurrentHostEdits(t *testing.T) {
	for _, crash := range []bool{false, true} {
		t.Run(fmt.Sprintf("crash=%t", crash), func(t *testing.T) {
			repo, git := gitSettingsProject(t)
			first := prepared(t, repo)
			boxGitConfig(t, first, "remote.origin.url", "/box/first")
			boxGitConfig(t, first, "branch.main.merge", "refs/heads/first")
			first.close()
			s := prepared(t, repo)
			boxGitConfig(t, s, "remote.origin.url", "/box/second")
			boxGitConfig(t, s, "branch.main.merge", "refs/heads/second")
			boxGitConfig(t, s, "remote.sibling.url", "/box/sibling")
			boxGitConfig(t, s, "branch.main.remote", "other")
			git("config", "remote.origin.url", "/host/new")
			git("config", "remote.sibling.url", "/host/sibling")
			git("config", "--unset", "branch.main.remote")
			if crash {
				s.lock.Close()
			} else {
				s.close()
			}
			next := prepared(t, repo)
			defer next.close()
			got := boxConfigList(t, next)
			for key, want := range map[string][]string{
				"remote.origin.url":  {"/host/new"},
				"remote.sibling.url": {"/host/sibling"},
				"branch.main.remote": nil,
				"branch.main.merge":  {"refs/heads/second"},
			} {
				if !slices.Equal(got[key], want) {
					t.Errorf("%s = %q, want %q", key, got[key], want)
				}
			}
		})
	}
}

func TestOldBoxCannotReplaceANewerGitSettingAfterHostChange(t *testing.T) {
	repo, git := gitSettingsProject(t)
	old := prepared(t, repo)
	boxGitConfig(t, old, "remote.origin.url", "/box/old")
	git("config", "remote.origin.url", "/host/new")
	newer := prepared(t, repo)
	boxGitConfig(t, newer, "remote.origin.url", "/box/new")
	newer.close()
	old.close()
	next := prepared(t, repo)
	defer next.close()
	if got := boxConfigList(t, next)["remote.origin.url"]; !slices.Equal(got, []string{"/box/new"}) {
		t.Fatalf("a stale box replaced a current edit: %q", got)
	}
}

func TestGitSettingsRecoveryWithOldOrIncompleteLaunchData(t *testing.T) {
	for _, kind := range []string{"legacy", "truncated"} {
		t.Run(kind, func(t *testing.T) {
			repo, git := gitSettingsProject(t)
			seed := prepared(t, repo)
			boxGitConfig(t, seed, "remote.origin.url", "/previous")
			boxGitConfig(t, seed, "user.name", "Retained")
			seed.close()

			box := prepared(t, repo)
			boxGitConfig(t, box, "remote.origin.url", "/changed")
			boxGitConfig(t, box, "branch.main.merge", "refs/heads/other")
			record := box.start.Initial
			if kind == "truncated" {
				record = []byte(`{"initial":`)
			}
			if err := os.WriteFile(box.dir+".initial", record, 0600); err != nil {
				t.Fatal(err)
			}
			box.lock.Close()
			git("config", "remote.origin.url", "/previous")
			next := prepared(t, repo)
			defer next.close()
			got := boxConfigList(t, next)
			wantMerge := "refs/heads/other"
			if kind == "truncated" {
				wantMerge = "refs/heads/main"
			}
			if !slices.Equal(got["remote.origin.url"], []string{"/previous"}) ||
				!slices.Equal(got["user.name"], []string{"Retained"}) ||
				!slices.Equal(got["branch.main.merge"], []string{wantMerge}) {
				t.Fatalf("recovered settings = %q", got)
			}
		})
	}
}

func linkedGitSettingsProject(t *testing.T) string {
	t.Helper()
	repo, git := gitSettingsProject(t)
	git("config", "include.path", "../shared.gitconfig")
	putHostFile(t, repo, "shared.gitconfig", "[project]\n\tvalue = included\n", 0644)
	link := filepath.Join(repo, ".git/config")
	if err := os.Mkdir(filepath.Join(repo, "settings"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(link, filepath.Join(repo, "settings/project")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../selected/project", link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("settings", filepath.Join(repo, "selected")); err != nil {
		t.Fatal(err)
	}
	return repo
}

func TestGitSettingsLinkedConfig(t *testing.T) {
	for _, mode := range []string{"save", "atomic host save", "restart", "retarget", "retarget before restart", "retarget after save"} {
		t.Run(mode, func(t *testing.T) {
			repo := linkedGitSettingsProject(t)
			host := filepath.Join(repo, "settings/project")
			text := readFile(t, host)
			box := prepared(t, repo)
			if got := boxConfigList(t, box)["include.path"]; !slices.Equal(got, []string{repo + "/.git/../shared.gitconfig"}) {
				t.Fatalf("include = %q", got)
			}
			boxGitConfig(t, box, "remote.origin.url", "/box")
			boxGitConfig(t, box, "branch.main.merge", "refs/heads/new")
			url, branch := "/box", "refs/heads/new"
			if mode == "atomic host save" {
				text = strings.Replace(text, "/host/origin.git", "/new", 1)
				putHostFile(t, repo, "next", text, 0644)
				if err := os.Rename(filepath.Join(repo, "next"), host); err != nil {
					t.Fatal(err)
				}
				url = "/new"
			}
			if mode == "retarget after save" {
				box.close()
			}
			if strings.HasPrefix(mode, "retarget") {
				// Same final file and host values. Only the link chain changes.
				if err := os.Symlink("./settings", filepath.Join(repo, "next")); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(filepath.Join(repo, "next"), filepath.Join(repo, "selected")); err != nil {
					t.Fatal(err)
				}
				url, branch = "/host/origin.git", "refs/heads/main"
			}
			if strings.HasSuffix(mode, "restart") {
				box.lock.Close()
			} else if mode != "retarget after save" {
				box.close()
			}
			next := prepared(t, repo)
			defer next.close()
			got := boxConfigList(t, next)
			if !slices.Equal(got["remote.origin.url"], []string{url}) || !slices.Equal(got["branch.main.merge"], []string{branch}) || readFile(t, host) != text {
				t.Fatalf("unexpected settings for %s: %v", mode, got)
			}
		})
	}
}

func TestGitSettingsLinkedConfigHonorsVisibility(t *testing.T) {
	for _, mode := range []string{"hidden", "ancestor", "link", "private", "hooks", "ignored", "alias", "outside"} {
		t.Run(mode, func(t *testing.T) {
			repo := linkedGitSettingsProject(t)
			view := gitConfigView{workdir: "/work"}
			switch mode {
			case "hidden", "ignored":
				putHostFile(t, repo, ".coopignore", "settings/project\n", 0644)
				if mode == "hidden" {
					snapshot, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil)
					if err != nil {
						t.Fatal(err)
					}
					view.snapshot = snapshot
				}
			case "ancestor":
				view.mounts = []Mount{{Kind: DirDecoy, Target: "/work/Settings"}}
			case "link":
				view.mounts = []Mount{{Kind: DirDecoy, Target: "/work/selected"}}
			case "private":
				view.mounts = []Mount{{Kind: Bind, Target: "/work/settings"}}
			case "hooks":
				view.hooks = []hookFolderCopy{{rel: "settings"}}
			case "alias":
				if err := os.Link(filepath.Join(repo, "settings/project"), filepath.Join(repo, "another")); err != nil {
					t.Fatal(err)
				}
			case "outside":
				outside := t.TempDir()
				putHostFile(t, outside, "project", "[core]\n", 0644)
				if err := os.Symlink(outside, filepath.Join(repo, "new")); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(filepath.Join(repo, "new"), filepath.Join(repo, "selected")); err != nil {
					t.Fatal(err)
				}
			}
			s, err := prepareGitSettings(repo, view, nothingMounted)
			if s != nil || err == nil {
				s.close()
				t.Fatalf("copied %s destination: %v", mode, err)
			}
		})
	}
}

func TestGitSettingsAbsoluteConfigFollowsTheDisk(t *testing.T) {
	repo := linkedGitSettingsProject(t)
	if err := os.Symlink("settings/nested", filepath.Join(repo, "jump")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, "settings/nested"), 0755); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, "project", "[remote \"origin\"]\n\turl = /other\n", 0644)
	if err := os.Symlink(repo, filepath.Join(repo, "root")); err != nil {
		t.Fatal(err)
	}
	target := repo + "//root/jump/../project"
	if rel, ok := projectRelative(repo, target); !ok || rel != "root/jump/../project" {
		t.Fatalf("absolute project path = %q, %t", rel, ok)
	}
	if err := os.Symlink(target, filepath.Join(repo, "new")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(repo, "new"), filepath.Join(repo, ".git/config")); err != nil {
		t.Fatal(err)
	}
	box := prepared(t, repo)
	defer box.close()
	if !slices.Equal(boxConfigList(t, box)["remote.origin.url"], []string{"/host/origin.git"}) {
		t.Fatal("read a different config from host Git")
	}
	cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
	spec := RunSpec{Repo: repo, ActivityRepo: repo, ActivityKind: forkspace.ExecutionInteractive, Ctx: t.Context()}
	g, run, _, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if got := localFixtureGit(t, run.Repo, "remote", "get-url", "origin"); got != "/host/origin.git" {
		t.Fatalf("session remote = %q", got)
	}
}

func TestGitSettingsRetainUnconfirmedLaunch(t *testing.T) {
	repo := linkedGitSettingsProject(t)
	root, err := gitSettingsRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
	var dir string
	spec := RunSpec{Ctx: ctx, Image: "i", Repo: repo, Cmd: []string{"true"}, Batch: true, Quiet: true,
		OnRuntimeLaunch: func() {
			defer cancel()
			files, err := filepath.Glob(filepath.Join(root, "boxes", "*", ".git", "config"))
			if err != nil || len(files) != 1 {
				t.Errorf("missing private config %v %v", files, err)
				return
			}
			dir = filepath.Dir(filepath.Dir(files[0]))
			boxGitConfig(t, &gitSettings{dir: dir}, "remote.origin.url", "/box")
		}}
	_, err = Run(cfg, recorderRuntime(t, filepath.Join(t.TempDir(), "runtime")), spec)
	if err == nil || dir == "" || len(loadSavedGitSettings(root)) != 0 {
		t.Fatalf("unconfirmed cancellation: %q %v", dir, err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
	next := prepared(t, repo)
	defer next.close()
	if !slices.Equal(boxConfigList(t, next)["remote.origin.url"], []string{"/box"}) {
		t.Fatal("lost private settings after confirmed retirement")
	}
}

func TestRootGitConfigMount(t *testing.T) {
	pinHome(t)
	repo, git := gitSettingsProject(t)
	git("config", "include.path", "../extra")
	path := filepath.Join(repo, ".git", "config")
	raw := readFile(t, path)
	settings := prepared(t, repo)
	defer settings.close()
	cfg := &config.Config{}
	var admission mountAdmission
	if _, _, err := admission.prepare(cfg, repo, "/work", nil); err != nil {
		t.Fatal(err)
	}
	ops := defaultCompositionArtifactOps()
	ops.parent = t.TempDir()
	if _, file, err := admission.coverConfig(settings.view, nil, ops); err != nil || file == "" || readFile(t, file) != raw {
		t.Fatalf("missing protection when launcher setup fails: %q %v", file, err)
	}
	mounts, file, err := admission.coverConfig(settings.view, settings, ops)
	if err != nil || file == "" || file == path || readFile(t, file) != raw {
		t.Fatalf("original config snapshot %q: %v", file, err)
	}
	var targets []string
	for _, m := range mounts {
		if m.Kind != Policy || !m.RO || m.Source != file {
			t.Fatalf("unexpected config mount: %+v", m)
		}
		targets = append(targets, m.targets()...)
	}
	if !slices.Contains(targets, "/work/.git/config") || foldsCase(path) && foldsCase(filepath.Dir(path)) && !slices.Contains(targets, "/work/.GiT/ConFig") {
		t.Fatal("missing config cover")
	}
	if err := admission.revalidate(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	swap := path + ".new"
	if err := os.WriteFile(swap, []byte(raw), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(swap, path); err != nil {
		t.Fatal(err)
	}
	if err := admission.revalidate(t.Context(), cfg); err == nil {
		t.Fatal("reused a parked mount after config replacement")
	}
	if _, _, err := admission.coverConfig(settings.view, settings, ops); err == nil {
		t.Fatal("admitted a replacement after preparing the launcher")
	}
	git("config", "user.name", "editor")
	if readFile(t, file) != raw {
		t.Fatal("editor write changed an active mount")
	}
}

func TestRootGitConfigMountKeepsLinkedLayouts(t *testing.T) {
	for _, kind := range []string{"hard link", "symbolic link"} {
		t.Run(kind, func(t *testing.T) {
			var repo string
			if kind == "hard link" {
				repo, _ = gitSettingsProject(t)
				if err := os.Link(filepath.Join(repo, ".git/config"), filepath.Join(repo, "other")); err != nil {
					t.Fatal(err)
				}
			} else {
				repo = linkedGitSettingsProject(t)
			}
			settings := prepared(t, repo)
			defer settings.close()
			admission := mountAdmission{repo: repo, workdir: "/work"}
			if mounts, file, err := admission.coverConfig(settings.view, settings, compositionArtifactOps{}); err != nil || len(mounts) != 0 || file != "" {
				t.Fatalf("linked config unexpectedly covered: %v, %q, %v", mounts, file, err)
			}
		})
	}
}

func TestRootGitConfigMountHonorsExistingCovers(t *testing.T) {
	repo, _ := gitSettingsProject(t)
	git, configName := ".git", "config"
	if foldsCase(filepath.Join(repo, ".git")) {
		git, configName = ".Git", "CONFIG"
	}
	for _, m := range []Mount{
		{Kind: Decoy, Target: "/work/.git/" + configName},
		{Kind: DirDecoy, Target: "/work/" + git},
		{Kind: Private, Target: "/work/.git"},
	} {
		view := gitConfigView{workdir: "/work", mounts: []Mount{m}}
		if settings, err := prepareGitSettings(repo, view, nil); err == nil || settings != nil {
			t.Errorf("exposed config under %s", m.Target)
		}
		if m.Kind != Decoy && view.visible(repo, resolved{final: ".git/hooks"}) {
			t.Errorf("exposed hooks under %s", m.Target)
		}
	}
	a := mountAdmission{repo: repo, workdir: "/work", spellings: spellingBudget{bytes: maxCoverBytes - 10}}
	if _, err := a.gitTargets("private", "hooks"); err == nil {
		t.Fatal("accepted an oversized argument list")
	}
}

func TestRootGitConfigMountConcurrentChanges(t *testing.T) {
	repo, _ := gitSettingsProject(t)
	hooks := filepath.Join(repo, ".git/hooks")
	if err := os.MkdirAll(hooks, 0755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	admit := func() *mountAdmission {
		t.Helper()
		a := &mountAdmission{}
		_, _, err := a.prepare(cfg, repo, "/work", nil)
		if err != nil {
			t.Fatal(err)
		}
		if a.git.hooks.id != (fileIdentity{}) {
			copies, failed, err := copyHookFolders(repo, t.TempDir(), []string{".git/hooks"}, func(string) bool { return false })
			if err != nil || len(failed) > 0 || len(copies) != 1 {
				t.Fatalf("hooks: %v %v", failed, err)
			}
			a.hookSeed = &copies[0].seed
		}
		if err := a.revalidate(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
		return a
	}
	change := func(name string, update func() error) {
		t.Helper()
		a := admit()
		if err := update(); err != nil {
			t.Fatal(err)
		}
		if err := a.revalidate(t.Context(), cfg); err == nil {
			t.Fatalf("stale launch after %s", name)
		}
	}
	hook := filepath.Join(hooks, "test-hook")
	change("creation", func() error { return os.WriteFile(hook, []byte("abc"), 0644) })
	change("edit", func() error { return os.WriteFile(hook, []byte("def"), 0644) })
	change("chmod", func() error { return os.Chmod(hook, 0755) })
	change("removal", func() error { return os.Remove(hook) })
	change("link", func() error { return os.Symlink("first", hook) })
	change("link replacement", func() error {
		if err := os.Remove(hook); err != nil {
			return err
		}
		return os.Symlink("other", hook)
	})
	if err := os.RemoveAll(hooks); err != nil {
		t.Fatal(err)
	}
	change("new hooks directory", func() error { return os.Mkdir(hooks, 0755) })
	configFile := filepath.Join(repo, ".git/config")
	data := readFile(t, configFile)
	if err := os.Remove(configFile); err != nil {
		t.Fatal(err)
	}
	change("new config", func() error { return os.WriteFile(configFile, []byte(data), 0644) })
}

func TestRootGitConfigMountHiddenByRule(t *testing.T) {
	repo, _ := gitSettingsProject(t)
	if err := os.Link(filepath.Join(repo, ".git/config"), filepath.Join(repo, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".git/hooks"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".coopignore"), []byte("config\nhooks\n"), 0644); err != nil {
		t.Fatal(err)
	}
	var a mountAdmission
	mounts, _, err := a.prepare(&config.Config{}, repo, "/work", nil)
	if err != nil {
		t.Fatal(err)
	}
	for target, kind := range map[string]MountKind{"/work/alias": Decoy, "/work/.git/config": Decoy, "/work/.git/hooks": DirDecoy} {
		if !slices.ContainsFunc(mounts, func(m Mount) bool { return m.Target == target && m.Kind == kind && m.RO }) {
			t.Errorf("missing cover at %s", target)
		}
	}
	if err := a.revalidate(t.Context(), &config.Config{}); err != nil {
		t.Fatal(err)
	}
	if settings, err := prepareGitSettings(repo, gitConfigView{workdir: "/work", mounts: mounts}, nil); err == nil || settings != nil {
		t.Fatal("hidden config seeded private settings")
	}
}

func TestRootGitConfigMountRawOnly(t *testing.T) {
	repo, _ := gitSettingsProject(t)
	file := filepath.Join(repo, ".git/config")
	raw := readFile(t, file) + "\n#" + strings.Repeat("x", maxGitConfig) + "\n"
	if err := os.WriteFile(file, []byte(raw), 0644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	var a mountAdmission
	mounts, _, err := a.prepare(cfg, repo, "/work", nil)
	if err != nil {
		t.Fatal(err)
	}
	view := gitConfigView{workdir: "/work", mounts: mounts}
	if !foldsCase(filepath.Dir(file)) {
		view.mounts = append(view.mounts, Mount{Kind: DirDecoy, Target: "/work/.GIT"})
	}
	if settings, err := prepareGitSettings(repo, view, nil); err == nil || settings != nil {
		t.Fatal("parsed oversized settings")
	}
	ops := defaultCompositionArtifactOps()
	ops.parent = t.TempDir()
	if _, copy, err := a.coverConfig(view, nil, ops); err != nil || copy == "" || readFile(t, copy) != raw {
		t.Fatalf("raw config: %q %v", copy, err)
	}
	if err := a.revalidate(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
}

func TestSessionLinkedConfig(t *testing.T) {
	for _, scenario := range []string{"visible", "absolute", "hidden", "outside", "alias", "private"} {
		t.Run(scenario, func(t *testing.T) {
			host, git := gitSettingsProject(t)
			const remote = "https://example.invalid/test.git"
			git("remote", "set-url", "origin", remote)
			git("config", "user.name", "LocalIdentity")
			link := filepath.Join(host, ".git/config")
			target := "settings/project"
			if scenario == "hidden" {
				target = ".env"
			}
			if scenario == "outside" {
				target = filepath.Join(t.TempDir(), "outside")
			}
			if scenario == "private" {
				target = ".agent/tasks/project"
			}
			at := target
			if !filepath.IsAbs(at) {
				at = filepath.Join(host, at)
			}
			if err := os.MkdirAll(filepath.Dir(at), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(link, at); err != nil {
				t.Fatal(err)
			}
			if scenario == "alias" {
				if err := os.Link(at, filepath.Join(host, "alias")); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "absolute" || scenario == "outside" {
				target = at
			} else {
				target = "../" + target
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
			spec := RunSpec{Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive, Ctx: ctx}
			g, run, _, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
			if g != nil {
				defer g.Close()
			}
			if scenario != "visible" && scenario != "absolute" {
				if err == nil && strings.Contains(readFile(t, filepath.Join(run.Repo, ".git/config")), remote) {
					t.Fatal("exported hidden or aliased config")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := localFixtureGit(t, run.Repo, "remote", "get-url", "origin"); got != remote {
				t.Fatalf("lost remote: %q", got)
			}
			before := readFile(t, at)
			putHostFile(t, run.Repo, "ordinary", "work", 0644)
			localFixtureGit(t, run.Repo, "add", "ordinary")
			localFixtureGit(t, run.Repo, "commit", "-qm", "work")
			if err := g.PublishSession(ctx); err != nil {
				t.Fatal(err)
			}
			assertSource(t, host, "ordinary", "work")
			if readFile(t, at) != before || localFixtureGit(t, host, "log", "-1", "--format=%s") != "work" {
				t.Fatal("linked publication changed host settings or lost commit")
			}
		})
	}
}

func TestSessionLinkedExclude(t *testing.T) {
	for _, target := range []string{"settings/info", ".agent/tasks/info", ".env"} {
		t.Run(target, func(t *testing.T) {
			host, _ := gitSettingsProject(t)
			exclude := filepath.Join(host, ".git/info/exclude")
			if err := os.Remove(exclude); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			const marker = "example-local-rule"
			putHostFile(t, host, target, marker+"\n", 0644)
			if err := os.Symlink(filepath.Join(host, target), exclude); err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
			spec := RunSpec{Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive, Ctx: t.Context()}
			g, run, _, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			body := readFile(t, filepath.Join(run.Repo, ".git/info/exclude"))
			if strings.Contains(body, marker) != (target == "settings/info") {
				t.Fatalf("wrong visibility for %s", target)
			}
		})
	}
}
