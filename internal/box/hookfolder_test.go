package box

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// hooksRepo is a repository with a tracked file and a pinned home, at its real path.
func hooksRepo(t *testing.T) (string, func(...string)) {
	t.Helper()
	pinHome(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, git := gitrepo.New(t)
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, "notes.txt", "notes\n", 0644)
	git("add", "-A")
	git("commit", "-qm", "fixtures")
	return repo, git
}

// A hooks folder counts as generated only when it is the folder host Git runs hooks from, or
// Husky's, it exists as a real folder, and Git tracks nothing in it.
func TestGeneratedHookFolders(t *testing.T) {
	repo, git := hooksRepo(t)
	if got := mountHookFolders(repo, new([]string)); got != nil {
		t.Fatalf("a project with no hooks folder = %q", got)
	}
	// Tracked hooks are source, whatever the setting says.
	putHostFile(t, repo, ".githooks/pre-commit", "true\n", 0755)
	git("add", "-A")
	git("config", "core.hooksPath", ".githooks")
	if got := mountHookFolders(repo, new([]string)); got != nil {
		t.Fatalf("a tracked hooks folder = %q", got)
	}
	// A folder the setting names that does not exist is never made.
	git("config", "core.hooksPath", "tools/hooks")
	if err := makeHuskyHooksFolder(repo); err != nil {
		t.Fatal(err)
	}
	if got := mountHookFolders(repo, new([]string)); got != nil {
		t.Fatalf("a missing hooks folder = %q", got)
	}
	if _, err := os.Lstat(filepath.Join(repo, "tools")); !os.IsNotExist(err) {
		t.Fatalf("the missing hooks folder was made: %v", err)
	}
	// One Git tracks nothing in is generated, also when the setting reaches it through a link.
	putHostFile(t, repo, "tools/hooks/pre-commit", "true\n", 0755)
	if got := mountHookFolders(repo, new([]string)); !slices.Equal(got, []string{"tools/hooks"}) {
		t.Fatalf("an untracked hooks folder = %q", got)
	}
	if err := os.Symlink("tools", filepath.Join(repo, "linked")); err != nil {
		t.Fatal(err)
	}
	git("config", "core.hooksPath", "linked/hooks")
	if got := mountHookFolders(repo, new([]string)); !slices.Equal(got, []string{"tools/hooks"}) {
		t.Fatalf("a hooks folder behind a link = %q", got)
	}
	// Git's own hooks folder is frozen whole already, and the top folder cannot be covered.
	for _, value := range []string{".git/hooks", ".", "notes.txt", "../outside"} {
		git("config", "core.hooksPath", value)
		if got := mountHookFolders(repo, new([]string)); got != nil {
			t.Fatalf("core.hooksPath = %s gives %q", value, got)
		}
	}
	// Husky's folder counts before any setting names it, and is made when .husky is there.
	git("config", "--unset", "core.hooksPath")
	if err := makeHuskyHooksFolder(repo); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(repo, ".husky")); !os.IsNotExist(err) {
		t.Fatalf(".husky was made in a project without Husky: %v", err)
	}
	putHostFile(t, repo, ".husky/pre-commit", "true\n", 0755)
	git("add", "-A")
	if got := mountHookFolders(repo, new([]string)); got != nil {
		t.Fatalf("before the folder is made = %q", got)
	}
	if err := makeHuskyHooksFolder(repo); err != nil {
		t.Fatal(err)
	}
	if got := mountHookFolders(repo, new([]string)); !slices.Equal(got, []string{".husky/_"}) {
		t.Fatalf("Husky's folder = %q", got)
	}
	// A project that tracks Husky's folder keeps it as source.
	putHostFile(t, repo, ".husky/_/h", "true\n", 0755)
	git("add", "-f", ".husky/_/h")
	if got := mountHookFolders(repo, new([]string)); got != nil {
		t.Fatalf("a tracked .husky/_ = %q", got)
	}
}

func TestGeneratedHookFoldersPreserveOtherBranches(t *testing.T) {
	repo, git := hooksRepo(t)
	git("checkout", "-qb", "with-hooks")
	putHostFile(t, repo, ".husky/_/source", "tracked\n", 0644)
	git("add", "-f", ".husky/_/source")
	git("commit", "-qm", "tracked on another branch")
	git("checkout", "-q", "main")
	putHostFile(t, repo, ".husky/_/.gitignore", "*\n", 0644)
	var unread []string
	if got := mountHookFolders(repo, &unread); len(got) != 0 || len(unread) != 0 {
		t.Fatalf("must stay shared for checkout: folders %v warnings %v", got, unread)
	}
	git("checkout", "-q", "with-hooks")
	data, err := os.ReadFile(filepath.Join(repo, ".husky/_/source"))
	if err != nil || string(data) != "tracked\n" {
		t.Fatalf("tracked source after checkout: %q, %v", data, err)
	}
}

func TestGeneratedHookFoldersInLinkedCheckout(t *testing.T) {
	_, git := hooksRepo(t)
	linked := filepath.Join(t.TempDir(), "linked")
	git("worktree", "add", "--detach", linked, "HEAD")
	putHostFile(t, linked, ".husky/_/.gitignore", "*\n", 0644)
	var unread []string
	if got := mountHookFolders(linked, &unread); !slices.Equal(got, []string{huskyHooksFolder}) || len(unread) != 0 {
		t.Fatalf("linked checkout: folders %v warnings %v", got, unread)
	}
}

// The host's generated hooks folder is frozen with every file in it, so nothing reaches it under
// another name, and none of it is offered to the box as a file to propose a change to. A tracked
// hooks folder has no rule. Replacing a generated file on the host, as Husky's install does,
// leaves a kept service's protection as it is.
func TestFilesystemSnapshotFreezesAGeneratedHooksFolder(t *testing.T) {
	repo, git := hooksRepo(t)
	putHostFile(t, repo, ".husky/pre-commit", "true\n", 0755)
	putHostFile(t, repo, ".githooks/pre-commit", "true\n", 0755)
	git("add", "-A")
	putHostFile(t, repo, ".husky/_/pre-commit", "true\n", 0755)
	putHostFile(t, repo, ".husky/_/.gitignore", "*", 0644)
	if err := os.Link(filepath.Join(repo, ".husky/_/pre-commit"), filepath.Join(repo, "alias")); err != nil {
		t.Fatal(err)
	}
	git("config", "core.hooksPath", ".husky/_")
	s, entries, reserved := snapshotFlags(t, repo, fsfilter.Profile{})
	for name, want := range map[string]uint32{
		".husky/_": fsfilter.Frozen, ".husky/_/pre-commit": fsfilter.Frozen, ".husky/_/.gitignore": fsfilter.Frozen, "alias": fsfilter.Frozen,
		".husky": 0, ".husky/pre-commit": 0, ".githooks": 0, ".githooks/pre-commit": 0,
	} {
		if entries[name] != want {
			t.Errorf("%s = %d, want %d", name, entries[name], want)
		}
	}
	for name := range reserved {
		if strings.HasPrefix(name, ".husky") {
			t.Errorf("%s is reserved", name)
		}
	}
	if !slices.Equal(s.hookFolders, []string{".husky/_"}) {
		t.Errorf("hook folders = %q", s.hookFolders)
	}
	if slices.ContainsFunc(s.claudePaths, func(name string) bool { return strings.HasPrefix(name, ".husky") }) {
		t.Errorf("a generated hook is offered for proposals: %q", s.claudePaths)
	}
	if err := s.revalidate(); err != nil {
		t.Fatal(err)
	}
	// The second name goes first: a file Husky replaces is no longer the one it names.
	if err := os.Remove(filepath.Join(repo, "alias")); err != nil {
		t.Fatal(err)
	}
	s, _, _ = snapshotFlags(t, repo, fsfilter.Profile{})
	before, err := s.digest()
	if err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, ".husky/_/next", "false\n", 0755)
	if err := os.Rename(filepath.Join(repo, ".husky/_/next"), filepath.Join(repo, ".husky/_/pre-commit")); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, ".husky/_/post-merge", "true\n", 0755)
	next, _, _ := snapshotFlags(t, repo, fsfilter.Profile{})
	if after, err := next.digest(); err != nil || after != before {
		t.Errorf("Husky's install on the host changed the service protection digest: %v", err)
	}
}

// The box's copy holds the folder's files with their permissions and its links as links. It
// leaves out what the box may not read, follows no link, and waits on no pipe.
func TestCopyHookFolders(t *testing.T) {
	repo, parent, outside := t.TempDir(), t.TempDir(), t.TempDir()
	putHostFile(t, repo, ".husky/_/pre-commit", "run\n", 0755)
	putHostFile(t, repo, ".husky/_/.gitignore", "*", 0644)
	putHostFile(t, repo, ".husky/_/deep/helper", "help\n", 0700)
	putHostFile(t, repo, ".husky/_/.env", "SECRET=1\n", 0600)
	putHostFile(t, repo, ".husky/_/private/key", "key\n", 0600)
	putHostFile(t, outside, "host-file", "outside\n", 0644)
	if err := os.Chmod(filepath.Join(repo, ".husky/_"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "host-file"), filepath.Join(repo, ".husky/_/linked")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(repo, ".husky/_/pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	hidden := map[string]bool{".husky/_/.env": true, ".husky/_/private": true}
	copies, failed, err := copyHookFolders(repo, parent, []string{".husky/_"}, func(rel string) bool { return hidden[rel] })
	if err != nil || len(failed) != 0 || len(copies) != 1 || copies[0].rel != ".husky/_" || filepath.Dir(copies[0].dir) != parent {
		t.Fatalf("copies = %+v, failed %q, err %v", copies, failed, err)
	}
	dir := copies[0].dir
	for name, want := range map[string]os.FileMode{".": os.ModeDir | 0755, "pre-commit": 0755, ".gitignore": 0644, "deep": os.ModeDir | 0700, "deep/helper": 0700, "linked": os.ModeSymlink} {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode(); got.Type() != want.Type() || want&os.ModeSymlink == 0 && got.Perm() != want.Perm() {
			t.Errorf("%s has mode %v, want %v", name, got, want)
		}
	}
	if data, err := os.ReadFile(filepath.Join(dir, "pre-commit")); err != nil || string(data) != "run\n" {
		t.Errorf("pre-commit = %q, %v", data, err)
	}
	if target, err := os.Readlink(filepath.Join(dir, "linked")); err != nil || target != filepath.Join(outside, "host-file") {
		t.Errorf("the link was not copied as a link: %q, %v", target, err)
	}
	for _, name := range []string{".env", "private", "pipe"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("%s is in the copy: %v", name, err)
		}
	}
	// The copy has files of its own: writing one leaves the host's as it was.
	if err := os.WriteFile(filepath.Join(dir, "pre-commit"), []byte("box\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(repo, ".husky/_/pre-commit")); string(data) != "run\n" {
		t.Errorf("the host's hook changed with the copy: %q", data)
	}
	// A hidden folder gets no copy at all, and a folder past the bounds an empty one.
	if copies, _, err := copyHookFolders(repo, parent, []string{".husky/_"}, func(rel string) bool { return rel == ".husky/_" }); err != nil || len(copies) != 0 {
		t.Fatalf("a hidden hooks folder was copied: %+v, %v", copies, err)
	}
	if copies, _, err := copyHookFolders(repo, parent, []string{".husky/_"}, func(rel string) bool { return rel == ".husky" }); err != nil || len(copies) != 0 {
		t.Fatalf("a private parent was exposed: %+v, %v", copies, err)
	}
	for i := range maxHookFolderEntries {
		putHostFile(t, repo, ".husky/_/many/"+strconv.Itoa(i), "", 0644)
	}
	copies, failed, err = copyHookFolders(repo, parent, []string{".husky/_"}, func(string) bool { return false })
	if err != nil || len(copies) != 1 || len(failed) != 1 || !strings.Contains(failed[0], ".husky/_: it holds more than") {
		t.Fatalf("a large folder: copies %+v, failed %q, err %v", copies, failed, err)
	}
	if left := folderNames(t, copies[0].dir); len(left) != 0 {
		t.Fatalf("a folder that could not be copied was left with %q", left)
	}
	if got := hookFolderArgs(copies, "/workspace"); !slices.Equal(got, []string{"-v", copies[0].dir + ":/workspace/.husky/_"}) {
		t.Fatalf("mount options = %q", got)
	}
}

// A filtered launch checks every mount again. The copy is a folder the launch made in its own
// run files, mounted inside the project, and passes; the same mount from a folder the launch did
// not make is refused.
func TestFilteredLaunchAcceptsTheHooksFolderCopy(t *testing.T) {
	f, _ := filteredFixture(t)
	dir, err := os.MkdirTemp(f.runfiles, "coop-git-hooks-")
	if err != nil {
		t.Fatal(err)
	}
	options := []string{"-v", f.record.Project + ":/workspace"}
	options = append(options, hookFolderArgs([]hookFolderCopy{{rel: ".husky/_", dir: dir}}, "/workspace")...)
	if err := f.validateMounts(slices.Clone(options), nil, []string{dir}); err != nil {
		t.Fatal("the hooks folder copy was refused:", err)
	}
	inside := filepath.Join(f.record.Project, "hooks-copy")
	if err := os.Mkdir(inside, 0700); err != nil {
		t.Fatal(err)
	}
	options = []string{"-v", f.record.Project + ":/workspace", "-v", inside + ":/workspace/.husky/_"}
	if err := f.validateMounts(options, nil, nil); err == nil {
		t.Fatal("a copy inside the project was accepted")
	}
}

func TestGeneratedHookFoldersFollowIncludedSettings(t *testing.T) {
	repo, git := hooksRepo(t)
	putHostFile(t, repo, "tracked/pre-commit", "true\n", 0755)
	git("add", "tracked")
	git("commit", "-qm", "keep source editable")
	putHostFile(t, repo, "generated/one/pre-commit", "true\n", 0755)
	putHostFile(t, repo, "generated/two/pre-commit", "true\n", 0755)
	if err := os.Symlink("generated", filepath.Join(repo, "alias")); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, "config/hooks", "[core]\n hooksPath = alias/one\n[includeIf \"onbranch:later\"]\n path = later\n", 0644)
	putHostFile(t, repo, "config/later", "[core]\n hooksPath = generated/one\n hooksPath = tracked\n", 0644)
	git("config", "include.path", "../config/hooks")
	git("config", "extensions.worktreeConfig", "true")
	putHostFile(t, repo, ".git/config.worktree", "[core]\n hooksPath = generated/two\n", 0644)
	want := []string{"generated/one", "generated/two"}
	for _, linked := range []bool{false, true} {
		if linked {
			cfg := filepath.Join(repo, ".git", "config")
			if err := os.Rename(cfg, filepath.Join(repo, "settings")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("../settings", cfg); err != nil {
				t.Fatal(err)
			}
		}
		var notes []string
		got := mountHookFolders(repo, &notes)
		if !slices.Equal(got, want) || len(notes) != 0 {
			t.Fatalf("linked=%t mount folders %q, notes %q", linked, got, notes)
		}
		s, flags, _ := snapshotFlags(t, repo, fsfilter.Profile{})
		if !slices.Equal(s.hookFolders, want) || flags["tracked/pre-commit"] != 0 || flags["generated/one/pre-commit"] != fsfilter.Frozen {
			t.Fatalf("linked=%t kernel folders %q, notes %q", linked, s.hookFolders, s.gitUnread)
		}
	}
}

func TestGeneratedHookFoldersUseDiskSpelling(t *testing.T) {
	repo, git := hooksRepo(t)
	putHostFile(t, repo, "Tools/Tracked/pre-commit", "true\n", 0755)
	git("add", "Tools/Tracked")
	git("commit", "-qm", "keep source editable")
	putHostFile(t, repo, "Tools/Generated/notice", "host\n", 0644)
	if !foldsCase(filepath.Join(repo, ".git")) {
		t.Skip("case-sensitive checkout")
	}
	// The history, disk and settings can each spell the same name differently.
	if err := os.Rename(filepath.Join(repo, "Tools/Tracked"), filepath.Join(repo, "Tools/TRACKED")); err != nil {
		t.Fatal(err)
	}
	git("config", "core.hooksPath", "tools/tracked")
	putHostFile(t, repo, "settings", "[core]\n hooksPath=tools/generated\n hooksPath=Tools/Generated\n", 0644)
	git("config", "include.path", "../settings")
	var notes []string
	got := mountHookFolders(repo, &notes)
	if !slices.Equal(got, []string{"Tools/Generated"}) || len(notes) != 0 {
		t.Fatalf("folders %q, notes %q", got, notes)
	}
}

func TestGeneratedHookFoldersRespectChildHistory(t *testing.T) {
	for _, kind := range []string{"worktree", "module", "sparse module"} {
		t.Run(kind, func(t *testing.T) {
			repo, git := hooksRepo(t)
			if kind == "worktree" {
				git("worktree", "add", "-q", "--detach", "local/child")
			} else {
				source, _ := gitrepo.NewCommitted(t)
				git("-c", "protocol.file.allow=always", "submodule", "add", "-q", "--name", "lib", source, "local/child")
				git("commit", "-qm", "module")
				if kind == "sparse module" {
					git("-C", "local/child", "sparse-checkout", "set", "--cone", "hooks")
				}
			}
			const child = "local/child"
			git("config", "core.hooksPath", child+"/hooks")
			putHostFile(t, repo, child+"/hooks/notice", "tracked\n", 0644)
			git("-C", child, "add", "hooks")
			check := func() {
				t.Helper()
				var notes []string
				if got := mountHookFolders(repo, &notes); len(got) != 0 {
					t.Errorf("mount hid tracked files in %q, notes %v", got, notes)
				}
				s, flags, _ := snapshotFlags(t, repo, fsfilter.Profile{})
				if len(s.hookFolders) != 0 || flags[child+"/hooks/notice"]&fsfilter.Frozen != 0 {
					t.Errorf("kernel hid tracked files in %q, notes %v", s.hookFolders, s.gitUnread)
				}
			}
			check()
			git("-C", child, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-qm", "tracked in child")
			git("-C", child, "branch", "hooks-history")
			git("-C", child, "switch", "-q", "--detach", "HEAD^")
			putHostFile(t, repo, child+"/hooks/notice", "local\n", 0644)
			check()
			if err := os.Symlink(child+"/hooks", filepath.Join(repo, "alias")); err != nil {
				t.Fatal(err)
			}
			git("config", "core.hooksPath", "alias")
			check()
			putHostFile(t, repo, child+"/hooks/.git", "gitdir: not-a-store\n", 0644)
			check()
			git("config", "core.hooksPath", child)
			check()
			git("config", "core.hooksPath", "local")
			check()
			git("config", "core.hooksPath", child+"/generated")
			putHostFile(t, repo, child+"/generated/notice", "generated\n", 0644)
			var notes []string
			if got := mountHookFolders(repo, &notes); !slices.Equal(got, []string{child + "/generated"}) {
				t.Errorf("untracked folder %q, notes %v", got, notes)
			}
		})
	}
}

func TestGeneratedHookFoldersIgnoreIncompleteRegistration(t *testing.T) {
	repo, git := hooksRepo(t)
	git("config", "core.hooksPath", "generated")
	putHostFile(t, repo, "generated/.git", "gitdir: ../.git/worktrees/empty\n", 0644)
	putHostFile(t, repo, ".git/worktrees/empty/gitdir", "../../../generated/.git\n", 0644)
	putHostFile(t, repo, "generated/notice", "local\n", 0644)
	var notes []string
	if got := mountHookFolders(repo, &notes); !slices.Equal(got, []string{"generated"}) {
		t.Fatalf("incomplete registration removed private hooks copy %v, %v", got, notes)
	}
}
