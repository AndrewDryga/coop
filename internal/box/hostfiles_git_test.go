package box

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// gitNamedIn reads what the host's Git settings name in repo, from a census as a launch does and
// from the disk as a review does, which must agree.
func gitNamedIn(t *testing.T, repo string) ([]string, []string) {
	t.Helper()
	inventory, err := filesystemObjects(repo)
	if err != nil {
		t.Fatal(err)
	}
	census := &hostFileTree{root: repo, inventory: inventory, children: map[string]map[string]string{}}
	named := readGitTargets(census)
	rows := func(paths []hostGitPath) []string {
		var out []string
		for _, p := range paths {
			out = append(out, p.Kind+" "+p.Path)
		}
		return out
	}
	got := rows(named.resolve(census))
	if disk := rows(currentGitPaths(repo)); !slices.Equal(disk, got) {
		t.Errorf("read from the disk = %q, from the census = %q", disk, got)
	}
	return got, named.unread
}

// The reader takes the attributes and excludes files and every include from the host's
// .git/config and from the files it includes inside the project, and nothing that leads out of
// the project. The folder core.hooksPath names is left alone, wherever the setting is.
func TestReadGitTargets(t *testing.T) {
	pinHome(t)
	outside := t.TempDir()
	for name, c := range map[string]struct {
		config string
		files  map[string]string
		want   []string
		unread string
	}{
		"no settings":       {config: "[core]\n\tbare = false\n"},
		"hooks folder":      {config: "[core]\n\thooksPath = .githooks\n"},
		"husky":             {config: "[core]\n\thooksPath = .husky/_\n"},
		"attributes":        {config: "[core]\n\tattributesFile = tools/attributes\n\texcludesFile = tools/excludes\n", want: []string{"attributes tools/attributes", "attributes tools/excludes"}},
		"any spelling":      {config: "[CORE]\n\tATTRIBUTESFILE = \"./tools/attributes\"\n", want: []string{"attributes tools/attributes"}},
		"absolute inside":   {config: "[core]\n\tattributesFile = REPO/tools/attributes\n", want: []string{"attributes tools/attributes"}},
		"absolute outside":  {config: "[core]\n\tattributesFile = " + outside + "/attributes\n"},
		"relative outside":  {config: "[core]\n\tattributesFile = ../elsewhere\n"},
		"home":              {config: "[core]\n\tattributesFile = ~/attributes\n"},
		"top folder":        {config: "[core]\n\tattributesFile = .\n"},
		"include":           {config: "[include]\n\tpath = ../.gitconfig\n", files: map[string]string{".gitconfig": "[core]\n\thooksPath = shared/hooks\n\texcludesFile = shared/excludes\n"}, want: []string{"settings .gitconfig", "attributes shared/excludes"}},
		"include in .git":   {config: "[include]\n\tpath = extra.config\n", want: []string{"settings .git/extra.config"}},
		"absolute include":  {config: "[include]\n\tpath = REPO/top.cfg\n", files: map[string]string{"top.cfg": "[include]\n\tpath = sub.cfg\n"}, want: []string{"settings top.cfg", "settings sub.cfg"}},
		"include outside":   {config: "[include]\n\tpath = " + outside + "/config\n"},
		"conditional":       {config: "[includeIf \"onbranch:never\"]\n\tpath = ../ci.config\n", files: map[string]string{"ci.config": "[core]\n\tattributesFile = ci\n"}, want: []string{"attributes ci", "settings ci.config"}},
		"include from sub":  {config: "[include]\n\tpath = ../conf/a\n", files: map[string]string{"conf/a": "[include]\n\tpath = b\n", "conf/b": "[core]\n\tattributesFile = h\n"}, want: []string{"settings conf/a", "settings conf/b", "attributes h"}},
		"include loop":      {config: "[include]\n\tpath = ../a\n", files: map[string]string{"a": "[include]\n\tpath = a\n[core]\n\tattributesFile = h\n"}, want: []string{"settings a", "attributes h"}},
		"broken settings":   {config: "[core\n\tattributesFile = tools/attributes\n", unread: ".git/config is not a settings file Git can list"},
		"broken include":    {config: "[core]\n\tattributesFile = tools/attributes\n[include]\n\tpath = ../bad\n", files: map[string]string{"bad": "[include\n"}, want: []string{"settings bad", "attributes tools/attributes"}, unread: "bad is not a settings file Git can list"},
		"include is folder": {config: "[include]\n\tpath = ../src\n", unread: "src is not a regular file"},
		"worktree settings": {config: "[core]\n", files: map[string]string{".git/config.worktree": "[include]\n\tpath = ../wt.cfg\n"}, want: []string{"settings wt.cfg"}},
		"through a file":    {config: "[include]\n\tpath = ../src/app.js/x.cfg\n", unread: "src/app.js/x.cfg leads out of the project or cannot be followed"},
	} {
		t.Run(name, func(t *testing.T) {
			repo, err := filepath.EvalSymlinks(fixture(t))
			if err != nil {
				t.Fatal(err)
			}
			putHostFile(t, repo, ".git/config", strings.ReplaceAll(c.config, "REPO", repo), 0644)
			for rel, body := range c.files {
				putHostFile(t, repo, rel, body, 0644)
			}
			got, unread := gitNamedIn(t, repo)
			slices.Sort(got)
			slices.Sort(c.want)
			if !slices.Equal(got, c.want) {
				t.Errorf("named %q, want %q", got, c.want)
			}
			if (c.unread == "") != (len(unread) == 0) || c.unread != "" && unread[0] != c.unread {
				t.Errorf("unread = %q, want %q", unread, c.unread)
			}
		})
	}
}

// Includes are followed four files deep and sixteen files in all. What lies past either bound is
// said, and what was read before it still counts.
func TestReadGitTargetsBoundsTheIncludes(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	putHostFile(t, repo, ".git/config", "[include]\n\tpath = ../c1\n", 0644)
	for i := 1; i <= 6; i++ {
		putHostFile(t, repo, fmt.Sprintf("c%d", i), fmt.Sprintf("[core]\n\tattributesFile = h%d\n[include]\n\tpath = c%d\n", i, i+1), 0644)
	}
	got, unread := gitNamedIn(t, repo)
	// c1 to c4 are read; c5 is named by c4, so it is protected, and is not read.
	for i, want := range map[string]bool{"attributes h4": true, "settings c5": true, "attributes h5": false, "settings c6": false} {
		if slices.Contains(got, i) != want {
			t.Errorf("%s named = %v, want %v (all: %q)", i, !want, want, got)
		}
	}
	if len(unread) != 1 || unread[0] != "c5 is included more than 4 files deep and was not read" {
		t.Errorf("unread = %q", unread)
	}

	wide := "[core]\n"
	for i := range 20 {
		wide += fmt.Sprintf("[include]\n\tpath = ../w%02d\n", i)
		putHostFile(t, repo, fmt.Sprintf("w%02d", i), fmt.Sprintf("[core]\n\tattributesFile = wide%02d\n", i), 0644)
	}
	putHostFile(t, repo, ".git/config", wide, 0644)
	putHostFile(t, repo, ".git/worktrees/side/config.worktree", "[include]\n\tpath = ../../../side.cfg\n", 0644)
	got, unread = gitNamedIn(t, repo)
	// The project's own file and fifteen included ones are read; all twenty are protected.
	if !slices.Contains(got, "attributes wide14") || slices.Contains(got, "attributes wide15") || !slices.Contains(got, "settings w19") || slices.Contains(got, "settings side.cfg") {
		t.Errorf("named %q", got)
	}
	if len(unread) != 1 || !strings.HasPrefix(unread[0], "more than 16 settings files are included") {
		t.Errorf("unread = %q", unread)
	}
}

// A .git/hooks, .git/info or .git/config that is a link into the project: what it leads to is what
// Git reads, so that is named too. A link that leaves the project names nothing.
func TestReadGitTargetsFollowsLinkedMetadata(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	putHostFile(t, repo, "tools/hooks/pre-commit", "true\n", 0755)
	putHostFile(t, repo, "tools/info/attributes", "* text\n", 0644)
	putHostFile(t, repo, "tools/git.config", "[core]\n\tattributesFile = tools/attrs\n", 0644)
	putHostFile(t, repo, "tools/wt.config", "[core]\n\texcludesFile = tools/wt-excludes\n", 0644)
	if err := os.Remove(filepath.Join(repo, ".git/config")); err != nil {
		t.Fatal(err)
	}
	for name, to := range map[string]string{"hooks": "../tools/hooks", "info": "../tools/info", "config": "../tools/git.config", "config.worktree": "../tools/wt.config"} {
		if err := os.Symlink(to, filepath.Join(repo, ".git", name)); err != nil {
			t.Fatal(err)
		}
	}
	got, unread := gitNamedIn(t, repo)
	slices.Sort(got)
	if want := []string{"attributes tools/attrs", "attributes tools/wt-excludes", "hooks tools/hooks", "info tools/info", "settings tools/git.config", "settings tools/wt.config"}; !slices.Equal(got, want) || len(unread) != 0 {
		t.Errorf("named %q (unread %q), want %q", got, unread, want)
	}
	_, entries, _ := snapshotFlags(t, repo, fsfilter.Profile{})
	for name, want := range map[string]uint32{
		"tools/hooks": fsfilter.Frozen, "tools/hooks/pre-commit": fsfilter.Frozen, "tools/info": fsfilter.Frozen, "tools/info/attributes": fsfilter.Frozen,
		"tools/git.config": fsfilter.ReadOnly, ".git/hooks": fsfilter.Frozen | fsfilter.ReadOnly, ".git/config": fsfilter.ReadOnly, "tools": fsfilter.Folder,
	} {
		if entries[name] != want {
			t.Errorf("%s = %d, want %d", name, entries[name], want)
		}
	}

	if err := os.Remove(filepath.Join(repo, ".git/config")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "config"), filepath.Join(repo, ".git/config")); err != nil {
		t.Fatal(err)
	}
	got, unread = gitNamedIn(t, repo)
	slices.Sort(got)
	if want := []string{"attributes tools/wt-excludes", "hooks tools/hooks", "info tools/info", "settings tools/wt.config"}; !slices.Equal(got, want) || len(unread) != 1 || unread[0] != ".git/config leads out of the project or cannot be followed" {
		t.Errorf("named %q (unread %q), want %q", got, unread, want)
	}
}

// Git hands an include's path to the disk as it is written, so ".." after a folder that is a link
// is the folder above the link's target. And a settings file reached by two names is read from
// each: a relative include in it starts from the folder of the name.
func TestReadGitTargetsWalksIncludePathsAsTheDiskDoes(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	putHostFile(t, repo, ".git/config", "[include]\n\tpath = ../link/a.cfg\n", 0644)
	putHostFile(t, repo, "deep/dir/a.cfg", "[include]\n\tpath = ../evil.cfg\n", 0644)
	if err := os.Symlink("deep/dir", filepath.Join(repo, "link")); err != nil {
		t.Fatal(err)
	}
	got, unread := gitNamedIn(t, repo)
	slices.Sort(got)
	if want := []string{"settings deep/dir/a.cfg", "settings deep/evil.cfg"}; !slices.Equal(got, want) || len(unread) != 0 {
		t.Errorf("named %q (unread %q), want %q", got, unread, want)
	}
	_, entries, reserved := snapshotFlags(t, repo, fsfilter.Profile{})
	if entries["link"] != fsfilter.ReadOnly || entries["deep/dir/a.cfg"] != fsfilter.ReadOnly || reserved["deep/evil.cfg"] != fsfilter.ReadOnly || reserved["evil.cfg"] != 0 {
		t.Errorf("entries %v, reserved %v", entries, reserved)
	}

	putHostFile(t, repo, ".git/config", "[include]\n\tpath = ../one/s.cfg\n\tpath = ../two/s.cfg\n", 0644)
	putHostFile(t, repo, "one/s.cfg", "[include]\n\tpath = rel.cfg\n", 0644)
	if err := os.Mkdir(filepath.Join(repo, "two"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../one/s.cfg", filepath.Join(repo, "two/s.cfg")); err != nil {
		t.Fatal(err)
	}
	got, unread = gitNamedIn(t, repo)
	slices.Sort(got)
	if want := []string{"settings one/rel.cfg", "settings one/s.cfg", "settings two/rel.cfg"}; !slices.Equal(got, want) || len(unread) != 0 {
		t.Errorf("named %q (unread %q), want %q", got, unread, want)
	}
}

// An include that names a folder, or a path with a file where it needs a folder, reads nothing
// today. What stands there cannot be moved aside by the box, which would then put a settings file
// of its own under the name.
func TestFilesystemSnapshotKeepsWhatStandsInAnIncludesPlace(t *testing.T) {
	repo := gitHooksFixture(t, "[include]\n\tpath = ../conf\n\tpath = ../tools/list/x.cfg\n")
	putHostFile(t, repo, "conf/inside.txt", "x\n", 0644)
	putHostFile(t, repo, "tools/list", "x\n", 0644)
	putHostFile(t, repo, "tools/other", "x\n", 0644)
	s, entries, _ := snapshotFlags(t, repo, fsfilter.Profile{})
	for name, want := range map[string]uint32{"conf": fsfilter.ReadOnly, "conf/inside.txt": 0, "tools/list": fsfilter.ReadOnly, "tools/other": 0, "tools": 0} {
		if entries[name] != want {
			t.Errorf("%s = %d, want %d", name, entries[name], want)
		}
	}
	if len(s.gitPaths) != 0 {
		t.Errorf("paths a box may propose for: %+v", s.gitPaths)
	}
	if err := s.revalidate(); err != nil {
		t.Fatal(err)
	}
}

func gitHooksFixture(t *testing.T, config string) string {
	t.Helper()
	pinHome(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, err := filepath.EvalSymlinks(fixture(t))
	if err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, ".git/config", config, 0644)
	return repo
}

// A file an include names and the attributes file are read-only, and a named path that does not
// exist yet cannot be made. The folder core.hooksPath names has no rule here, where Git cannot say
// what it tracks (hookfolder_test.go has the folder Git tracks nothing in), and neither has
// anything in a project whose settings name nothing.
func TestFilesystemSnapshotProtectsWhatGitSettingsName(t *testing.T) {
	repo := gitHooksFixture(t, "[core]\n\thooksPath = .githooks\n\tattributesFile = tools/attributes\n[include]\n\tpath = ../.gitconfig\n\tpath = ../absent/shared.config\n")
	putHostFile(t, repo, ".githooks/pre-commit", "true\n", 0755)
	putHostFile(t, repo, ".husky/_/pre-commit", "true\n", 0755)
	putHostFile(t, repo, ".husky/pre-commit", "true\n", 0755)
	putHostFile(t, repo, ".gitconfig", "[core]\n\texcludesFile = tools/excludes\n\thooksPath = .husky/_\n", 0644)
	putHostFile(t, repo, "tools/attributes", "* text\n", 0644)
	putHostFile(t, repo, "tools/other", "x\n", 0644)
	// An included file that already has a second name in the project is labelled through it too.
	if err := os.Link(filepath.Join(repo, ".gitconfig"), filepath.Join(repo, "src/config-alias")); err != nil {
		t.Fatal(err)
	}
	s, entries, reserved := snapshotFlags(t, repo, fsfilter.Profile{})
	for name, want := range map[string]uint32{
		".gitconfig": fsfilter.ReadOnly, "src/config-alias": fsfilter.ReadOnly, "tools/attributes": fsfilter.ReadOnly,
		".githooks": 0, ".githooks/pre-commit": 0, ".husky": 0, ".husky/_": 0, ".husky/_/pre-commit": 0, ".husky/pre-commit": 0, "tools": fsfilter.Folder, "tools/other": 0,
	} {
		if entries[name] != want {
			t.Errorf("%s = %d, want %d", name, entries[name], want)
		}
	}
	for name, want := range map[string]uint32{"tools/excludes": fsfilter.ReadOnly, "absent": fsfilter.Folder, "absent/shared.config": fsfilter.ReadOnly} {
		if reserved[name] != want {
			t.Errorf("reserved %s = %d, want %d", name, reserved[name], want)
		}
	}
	for name := range reserved {
		if strings.HasPrefix(name, ".husky/") || strings.HasPrefix(name, ".githooks") {
			t.Errorf("%s is reserved", name)
		}
	}
	// This fixture has a config but no index or refs. Both hook folders
	// must remain shared, with a diagnostic for each inconclusive read.
	if len(s.gitUnread) != 2 || !strings.HasPrefix(s.gitUnread[0], ".husky/_ stays shared") || !strings.HasPrefix(s.gitUnread[1], ".githooks stays shared") {
		t.Errorf("unread: %q", s.gitUnread)
	}
	if err := s.revalidate(); err != nil {
		t.Fatal(err)
	}
	want := []hostGitPath{
		{Path: ".gitconfig", Kind: hostsurface.GitSettingsFile}, {Path: "absent/shared.config", Kind: hostsurface.GitSettingsFile},
		{Path: "tools/attributes", Kind: hostsurface.GitAttributesFile}, {Path: "tools/excludes", Kind: hostsurface.GitAttributesFile},
	}
	if !slices.Equal(s.gitPaths, want) {
		t.Errorf("git paths = %+v, want %+v", s.gitPaths, want)
	}

	// The same files in a project whose settings name none of them are ordinary files.
	putHostFile(t, repo, ".git/config", "[core]\n", 0644)
	_, entries, reserved = snapshotFlags(t, repo, fsfilter.Profile{})
	for _, name := range []string{".gitconfig", "tools/attributes"} {
		if entries[name] != 0 {
			t.Errorf("%s = %d in a project whose settings do not name it", name, entries[name])
		}
	}
	if _, kept := reserved["tools/excludes"]; kept {
		t.Error("tools/excludes is reserved in a project whose settings do not name it")
	}
}

// Settings that cannot be read protect what was read and do not stop the launch.
func TestFilesystemSnapshotWithGitSettingsThatCannotBeRead(t *testing.T) {
	repo := gitHooksFixture(t, "[core\n\tattributesFile = tools/attributes\n")
	putHostFile(t, repo, "tools/attributes", "* text\n", 0644)
	s, entries, _ := snapshotFlags(t, repo, fsfilter.Profile{})
	if entries["tools/attributes"] != 0 || entries[".git/config"] != fsfilter.ReadOnly {
		t.Errorf("with settings Git cannot list: tools/attributes = %d, .git/config = %d", entries["tools/attributes"], entries[".git/config"])
	}
	if len(s.gitUnread) != 1 || s.gitUnread[0] != ".git/config is not a settings file Git can list" {
		t.Errorf("unread = %q", s.gitUnread)
	}
}

// A kept service is not replaced when the person saves the included settings file or makes the
// excludes file under its reserved name: its rules deny those paths by name. A file the settings
// include for the first time is a rule it lacks.
func TestGitNamedFilesCountInTheServiceDigestByName(t *testing.T) {
	repo := gitHooksFixture(t, "[core]\n\texcludesFile = tools/excludes\n[include]\n\tpath = ../.gitconfig\n")
	putHostFile(t, repo, ".gitconfig", "[core]\n", 0644)
	putHostFile(t, repo, "tools/other", "x\n", 0644)
	digest := func() string {
		t.Helper()
		next, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		sum, err := next.digest()
		if err != nil {
			t.Fatal(err)
		}
		return sum
	}
	save := func(name, body string) {
		t.Helper()
		putHostFile(t, repo, name+".next", body, 0644)
		if err := os.Rename(filepath.Join(repo, name+".next"), filepath.Join(repo, name)); err != nil {
			t.Fatal(err)
		}
	}
	before := digest()
	save(".gitconfig", "[core]\n\tbare = false\n")
	putHostFile(t, repo, "tools/excludes", "*.log\n", 0644)
	if digest() != before {
		t.Error("a host edit of an included settings file or a new excludes file changed the service protection digest")
	}
	// A branch switch on the host that removes the included file and brings it back.
	if err := os.Remove(filepath.Join(repo, ".gitconfig")); err != nil {
		t.Fatal(err)
	}
	if digest() != before {
		t.Error("an included file removed on the host changed the service protection digest")
	}
	putHostFile(t, repo, ".gitconfig", "[core]\n", 0644)
	save(".git/config", "[core]\n\texcludesFile = tools/excludes\n[include]\n\tpath = ../.gitconfig\n\tpath = ../tools/other\n")
	if digest() == before {
		t.Error("a file the settings include for the first time kept the service protection digest")
	}

	// Both branches require a real directory for the include, even
	// if only one branch contains that directory.
	save(".git/config", "[include]\n\tpath = ../conf/shared.cfg\n")
	putHostFile(t, repo, "conf/shared.cfg", "[core]\n", 0644)
	present := digest()
	_, entries, _ := snapshotFlags(t, repo, fsfilter.Profile{})
	if entries["conf"] != fsfilter.Folder {
		t.Fatal("missing path rule on existing folder")
	}
	if err := os.RemoveAll(filepath.Join(repo, "conf")); err != nil {
		t.Fatal(err)
	}
	absent := digest()
	_, _, reserved := snapshotFlags(t, repo, fsfilter.Profile{})
	if reserved["conf"] != fsfilter.Folder {
		t.Fatal("missing path rule on absent folder")
	}
	putHostFile(t, repo, "conf/shared.cfg", "[core]\n\tbare = false\n", 0644)
	if digest() != present {
		t.Error("the folder back with an edited file is not the rule set it was")
	}
	if absent != present {
		t.Error("switching branches changed the rules for the same include")
	}
}

// linkedHooksFixture is a project whose .git/hooks is a link to tools/hooks, with one hook, and
// whose settings include .gitconfig.
func linkedHooksFixture(t *testing.T) string {
	t.Helper()
	repo := gitHooksFixture(t, "[include]\n\tpath = ../.gitconfig\n")
	putHostFile(t, repo, ".gitconfig", "[core]\n", 0644)
	putHostFile(t, repo, "tools/hooks/pre-commit", "true\n", 0755)
	putHostFile(t, repo, "tools/hooks/pre-push", "true\n", 0755)
	if err := os.Symlink("../tools/hooks", filepath.Join(repo, ".git/hooks")); err != nil {
		t.Fatal(err)
	}
	return repo
}

func gitProposals(t *testing.T, repo string) *hostFilesBox {
	t.Helper()
	snapshot, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	box, err := prepareHostFiles(t.Context(), repo, snapshot, "claude", "")
	if err != nil || box == nil {
		t.Fatalf("prepareHostFiles = %v, %v", box, err)
	}
	t.Cleanup(box.close)
	return box
}

// A box gets a copy of the included settings file and of each hook in the folder a linked
// .git/hooks leads to, and the host records which paths its Git settings led to. The box proposes
// a changed settings file, a changed hook and a new hook; a yes writes exactly those.
func TestHostFilesProposeGitSettingsAndLinkedHooks(t *testing.T) {
	repo := linkedHooksFixture(t)
	putHostFile(t, repo, "src/app.js", "1\n", 0644)
	box := gitProposals(t, repo)
	for rel, want := range map[string]string{"tools/hooks/pre-commit": "true\n", ".gitconfig": "[core]\n"} {
		if got := hostFileBody(t, filepath.Join(box.Source(), rel)); got != want {
			t.Errorf("seeded %s = %q", rel, got)
		}
	}
	if info, err := os.Stat(filepath.Join(box.Source(), "tools/hooks/pre-commit")); err != nil || info.Mode().Perm() != 0755 {
		t.Errorf("seeded hook mode = %v, %v", info, err)
	}
	if got := len(hostFileReview(t, repo).Changes); got != 0 {
		t.Fatalf("an untouched folder proposes %d changes", got)
	}
	putHostFile(t, box.Source(), "tools/hooks/pre-commit", "true\ntrue\n", 0755)
	putHostFile(t, box.Source(), "tools/hooks/commit-msg", "true\n", 0755)
	putHostFile(t, box.Source(), ".gitconfig", "[core]\n\tbare = false\n", 0644)
	// A file outside what the settings lead to is not a proposal, whatever the box puts there.
	putHostFile(t, box.Source(), "src/app.js", "2\n", 0644)
	putHostFile(t, box.Source(), ".githooks/pre-commit", "true\n", 0755)
	review := hostFileReview(t, repo)
	if got, want := hostFileOperations(review), []string{"modify .gitconfig", "create tools/hooks/commit-msg", "modify tools/hooks/pre-commit"}; !slices.Equal(got, want) {
		t.Fatalf("review = %q, want %q", got, want)
	}
	for i, want := range []string{hostsurface.GitTrigger(hostsurface.GitSettingsFile), hostsurface.GitTrigger(hostsurface.GitHooksFolder), hostsurface.GitTrigger(hostsurface.GitHooksFolder)} {
		if review.Changes[i].Trigger != want || want == "" {
			t.Errorf("%s trigger = %q", review.Changes[i].Path, review.Changes[i].Trigger)
		}
	}
	if paths, err := PendingHostFilePaths(repo); err != nil || !slices.Equal(paths, []string{".gitconfig", "tools/hooks/commit-msg", "tools/hooks/pre-commit"}) {
		t.Errorf("pending paths = %q, %v", paths, err)
	}
	result, err := review.Publish(t.Context())
	if err != nil || !slices.Equal(result.Published, []string{".gitconfig", "tools/hooks/commit-msg", "tools/hooks/pre-commit"}) {
		t.Fatalf("published %+v, %v", result, err)
	}
	for rel, want := range map[string]string{"tools/hooks/pre-commit": "true\ntrue\n", "tools/hooks/commit-msg": "true\n", ".gitconfig": "[core]\n\tbare = false\n", "src/app.js": "1\n", ".githooks/pre-commit": "absent"} {
		if got := hostFileBody(t, filepath.Join(repo, rel)); got != want {
			t.Errorf("%s = %q, want %q", rel, got, want)
		}
	}
	if info, err := os.Stat(filepath.Join(repo, "tools/hooks/commit-msg")); err != nil || info.Mode().Perm() != 0755 {
		t.Errorf("new hook mode = %v, %v", info, err)
	}
	// The project had no .claude, and the folder the files were staged in is gone again.
	if _, err := os.Lstat(filepath.Join(repo, ".claude")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf(".claude after the publication: %v", err)
	}
	if got := len(hostFileReview(t, repo).Changes); got != 0 {
		t.Errorf("%d changes left after the publication", got)
	}
}

// The paths a box may propose for are the ones the host's Git settings lead to now, not only when
// the box started. Once the settings no longer include the file, and .git/hooks is a real folder
// again, a proposal is refused with the reason, shown or not, and a yes that was read before
// writes nothing.
func TestHostFilesRefuseAGitPathTheSettingsNoLongerName(t *testing.T) {
	repo := linkedHooksFixture(t)
	box := gitProposals(t, repo)
	putHostFile(t, box.Source(), ".gitconfig", "[core]\n\tbare = false\n", 0644)
	putHostFile(t, box.Source(), "tools/hooks/new", "true\n", 0755)
	if err := os.Remove(filepath.Join(box.Source(), "tools/hooks/pre-push")); err != nil {
		t.Fatal(err)
	}
	read := hostFileReview(t, repo)
	if got, want := hostFileOperations(read), []string{"modify .gitconfig", "create tools/hooks/new", "delete tools/hooks/pre-push"}; !slices.Equal(got, want) {
		t.Fatalf("review = %q, want %q", got, want)
	}
	named, err := PendingHostFilePaths(repo)
	if err != nil {
		t.Fatal(err)
	}

	putHostFile(t, repo, ".git/config", "[core]\n", 0644)
	if err := os.Remove(filepath.Join(repo, ".git/hooks")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, ".git/hooks"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := read.Publish(t.Context()); !errors.Is(err, ErrHostFilesChanged) {
		t.Fatalf("a review read before the settings changed was applied: %v", err)
	}
	now := hostFileReview(t, repo)
	if got, want := hostFileOperations(now), []string{"modify .gitconfig refused", "create tools/hooks/new refused", "delete tools/hooks/pre-push refused"}; !slices.Equal(got, want) {
		t.Fatalf("review = %q, want %q", got, want)
	}
	for _, change := range now.Changes {
		if change.Refused != hostFileUnnamed || change.Diff != nil {
			t.Errorf("%s: refused %q, diff %v", change.Path, change.Refused, change.Diff)
		}
	}
	// The list of waiting paths reads no settings and names the same changes by the same keys.
	if after, err := PendingHostFilePaths(repo); err != nil || !slices.Equal(after, named) {
		t.Errorf("pending paths = %q, %v, want %q", after, err, named)
	}
	result, err := now.Publish(t.Context())
	if err != nil || len(result.Published) != 0 {
		t.Fatalf("published %+v, %v", result, err)
	}
	for rel, want := range map[string]string{".gitconfig": "[core]\n", "tools/hooks/pre-push": "true\n", "tools/hooks/new": "absent"} {
		if got := hostFileBody(t, filepath.Join(repo, rel)); got != want {
			t.Errorf("%s = %q, want %q", rel, got, want)
		}
	}
	// Shown once with the reason, then not again.
	if paths, err := PendingHostFilePaths(repo); err != nil || len(paths) != 0 {
		t.Errorf("pending after the answer = %q, %v", paths, err)
	}
}

// A publication of these files is all of the reviewed ones or none: when the second cannot go in
// as reviewed, the one written before it is put back as it was.
func TestHostFilesPublishOfGitFilesIsAllOrNothing(t *testing.T) {
	repo := linkedHooksFixture(t)
	box := gitProposals(t, repo)
	putHostFile(t, box.Source(), ".gitconfig", "[core]\n\tbare = false\n", 0644)
	putHostFile(t, box.Source(), "tools/hooks/commit-msg", "true\n", 0755)
	putHostFile(t, box.Source(), "tools/hooks/pre-push", "true\ntrue\n", 0755)
	alias := filepath.Join(repo, "alias")
	hostFilePublishStep = func(at string, dir *os.File, name string) error {
		if at != "renamed" || name != "pre-push" {
			return nil
		}
		return unix.Linkat(int(dir.Fd()), name, unix.AT_FDCWD, alias, 0)
	}
	t.Cleanup(func() { hostFilePublishStep = nil })
	result, err := hostFileReview(t, repo).Publish(t.Context())
	if !errors.Is(err, ErrHostFilesConflict) || len(result.Published) != 0 || len(result.NotRestored) != 0 {
		t.Fatalf("published %+v, %v", result, err)
	}
	if want := []string{".gitconfig", "tools/hooks/commit-msg", "tools/hooks/pre-push"}; !slices.Equal(result.Restored, want) {
		t.Errorf("restored %q, want %q", result.Restored, want)
	}
	for rel, want := range map[string]string{".gitconfig": "[core]\n", "tools/hooks/pre-push": "true\n", "tools/hooks/commit-msg": "absent"} {
		if got := hostFileBody(t, filepath.Join(repo, rel)); got != want {
			t.Errorf("%s = %q, want %q", rel, got, want)
		}
	}
	if _, err := os.Lstat(filepath.Join(repo, ".claude")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf(".claude after the failed publication: %v", err)
	}
}

// The agents in a box are told which files Git's settings lead to in this project. A project
// with none gets the note it always had, and no project's note names a hooks folder.
func TestHostFilesNoteNamesTheGitSettingsFiles(t *testing.T) {
	note := hostFilesNoteFor([]hostGitPath{{Path: ".gitconfig", Kind: hostsurface.GitSettingsFile}, {Path: "tools/attributes", Kind: hostsurface.GitAttributesFile}})
	for _, want := range []string{"Git there reads .gitconfig, tools/attributes because its settings name them", HostFilesPath + "/.claude/settings.json"} {
		if !strings.Contains(note, want) {
			t.Errorf("the note lacks %q:\n%s", want, note)
		}
	}
	if strings.Contains(hostFilesNote, "Git") || hostFilesNoteFor(nil) != hostFilesNote {
		t.Errorf("the note of a project whose Git settings name nothing:\n%s", hostFilesNote)
	}
}

// A proposal counts by the folded name, which a Mac's disk opens as the same file. Where the host
// has no such path under the proposal's spelling, a yes would write an ordinary new file beside
// the one Git reads, so the proposal is refused with the host's spelling.
func TestHostFilesRefuseAGitProposalUnderAnotherSpelling(t *testing.T) {
	repo := gitHooksFixture(t, "[include]\n\tpath = ../conf/shared.cfg\n")
	putHostFile(t, repo, "tools/hooks/pre-commit", "true\n", 0755)
	if err := os.Symlink("../tools/hooks", filepath.Join(repo, ".git/hooks")); err != nil {
		t.Fatal(err)
	}
	box := gitProposals(t, repo)
	// The included file does not exist, so no disk opens Conf as conf.
	putHostFile(t, box.Source(), "Conf/shared.cfg", "[core]\n", 0644)
	putHostFile(t, box.Source(), "Tools/Hooks/commit-msg", "true\n", 0755)
	_, err := os.Lstat(filepath.Join(repo, "Tools/Hooks"))
	folds := err == nil
	want := []string{"create Conf/shared.cfg refused", "create Tools/Hooks/commit-msg refused"}
	if folds { // this disk opens Tools/Hooks as tools/hooks, in the box's folder and in the project
		want[1] = "create tools/hooks/commit-msg"
	}
	review := hostFileReview(t, repo)
	if got := hostFileOperations(review); !slices.Equal(got, want) {
		t.Fatalf("review = %q, want %q", got, want)
	}
	if reason := review.Changes[0].Refused; !strings.Contains(reason, "the project spells it conf/shared.cfg") {
		t.Errorf("refused: %q", reason)
	}
	result, err := review.Publish(t.Context())
	if err != nil || len(result.Published) != len(review.Applicable()) {
		t.Fatalf("published %+v, %v", result, err)
	}
	if _, err := os.Lstat(filepath.Join(repo, "Conf")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Conf after the publication: %v", err)
	}
	if got := hostFileBody(t, filepath.Join(repo, "tools/hooks/commit-msg")); folds != (got == "true\n") {
		t.Errorf("tools/hooks/commit-msg = %q on a disk that folds names: %v", got, folds)
	}
	// Under the host's spelling it is a proposal.
	if err := os.RemoveAll(filepath.Join(box.Source(), "Conf")); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, box.Source(), "conf/shared.cfg", "[core]\n", 0644)
	if got := hostFileOperations(hostFileReview(t, repo)); !slices.Contains(got, "create conf/shared.cfg") {
		t.Errorf("review = %q", got)
	}
}

func TestHostFilesPinCheckout(t *testing.T) {
	for _, change := range []string{"branch", "replacement", "staged", "flag", "intent", "sparse", "common sparse", "worktree config", "during publish", "after rename", "editor", "busy", "related commit", "unrelated", "dismiss"} {
		t.Run(change, func(t *testing.T) {
			pinHome(t)
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			repo, git := gitSettingsProject(t)
			const helper = "tools/review.js"
			putHostFile(t, repo, helper, "// base\n", 0644)
			if change == "intent" {
				putHostFile(t, repo, helper, "", 0644)
				git("add", "-N", "--", helper)
			} else {
				git("add", "--", helper)
				git("commit", "-qm", "helper")
			}
			box := gitProposals(t, repo)
			putHostFile(t, box.Source(), ".mcp.json", reviewedServer, 0644)
			box.close()
			r := hostFileReview(t, repo)
			if len(r.Applicable()) != 1 || r.checkout == "" {
				t.Fatalf("missing checkout: %+v", r)
			}
			switch change {
			case "replacement":
				git("replace", "HEAD", "HEAD^")
			case "branch":
				git("switch", "-qc", "same-content")
			case "staged":
				putHostFile(t, repo, helper, "// staged\n", 0644)
				git("add", "--", helper)
				putHostFile(t, repo, helper, "// base\n", 0644)
			case "intent":
				git("add", "--", helper)
			case "flag":
				git("update-index", "--skip-worktree", helper)
			case "common sparse":
				git("config", "core.sparseCheckout", "true")
			case "worktree config":
				git("config", "extensions.worktreeConfig", "true")
			case "sparse":
				putHostFile(t, repo, ".git/info/sparse-checkout", "/*\n", 0644)
			case "related commit":
				putHostFile(t, repo, helper, "// update\n", 0644)
				git("commit", "-qam", "same branch")
				putHostFile(t, repo, helper, "// base\n", 0644)
				git("add", "--", helper)
			case "busy":
				putHostFile(t, repo, ".git/index.lock", "updating", 0600)
				if _, err := r.Publish(t.Context()); !errors.Is(err, ErrHostFilesChanged) {
					t.Fatalf("busy checkout: %v", err)
				}
				if got := hostFileBody(t, filepath.Join(repo, ".git/index.lock")); got != "updating" {
					t.Fatal("lock changed")
				}
				return
			case "editor":
				hostFilePublishStep = func(step string, _ *os.File, _ string) error {
					if step == "prepared" {
						putHostFile(t, repo, ".mcp.json", "{}\n", 0644)
					}
					return nil
				}
				t.Cleanup(func() { hostFilePublishStep = nil })
				if _, err := r.Publish(t.Context()); !errors.Is(err, ErrHostFilesChanged) {
					t.Fatal(err)
				}
				if hostFileBody(t, filepath.Join(repo, ".mcp.json")) != "{}\n" {
					t.Fatal("lost simultaneous save")
				}
				return
			case "during publish", "after rename":
				hostFilePublishStep = func(step string, _ *os.File, _ string) error {
					if step == "staged" && change == "during publish" || step == "renamed" && change == "after rename" {
						git("switch", "-qc", "later")
					}
					return nil
				}
				t.Cleanup(func() { hostFilePublishStep = nil })
			case "unrelated":
				git("config", "remote.backup.url", "https://example.invalid/repo")
				putHostFile(t, repo, "outside", "new commit\n", 0644)
				git("add", "--", "outside")
				git("commit", "-qm", "outside")
				putHostFile(t, repo, "source", "staged\n", 0644)
				git("add", "--", "source")
				putHostFile(t, repo, "source", "editor save\n", 0644)
				if _, err := r.Publish(t.Context()); err != nil {
					t.Fatal(err)
				}
				if got := hostFileBody(t, filepath.Join(repo, "source")); got != "editor save\n" {
					t.Fatal("outside edit changed")
				}
				if staged, err := forkspace.ObserveGit(t.Context(), repo, "show", ":source"); err != nil || string(staged) != "staged\n" {
					t.Fatal("outside staging changed", err)
				}
				return
			case "dismiss":
				if _, err := r.Dismiss(t.Context()); err != nil {
					t.Fatal(err)
				}
				git("switch", "-qc", "later")
				if hostFileReview(t, repo).Pending() {
					t.Fatal("dismissed proposal returned")
				}
				return
			}
			if _, err := r.Publish(t.Context()); !errors.Is(err, ErrHostFilesChanged) {
				t.Fatalf("stale approval: %v", err)
			}
			hostFilePublishStep = nil
			if _, err := os.Stat(filepath.Join(repo, ".mcp.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("stale version reached the project")
			}
			fresh := hostFileReview(t, repo)
			if len(fresh.Applicable()) != 1 || r.Digest() == fresh.Digest() {
				t.Fatal("missing replacement review")
			}
			if _, err := fresh.Publish(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestHostFilesKeepOutsideReplacementAfterRename(t *testing.T) {
	repo, start := hostFilesFixture(t)
	box := start()
	putHostFile(t, box.Source(), ".claude/settings.json", "{}\n", 0644)
	box.close()
	file := filepath.Join(repo, ".claude/settings.json")
	const editor = "{\"editor\":true}\n"
	hostFilePublishStep = func(step string, _ *os.File, name string) error {
		if step == "renamed" && name == "settings.json" {
			putHostFile(t, repo, "editor.tmp", editor, 0644)
			return os.Rename(filepath.Join(repo, "editor.tmp"), file)
		}
		return nil
	}
	t.Cleanup(func() { hostFilePublishStep = nil })
	result, err := hostFileReview(t, repo).Publish(t.Context())
	if !errors.Is(err, ErrHostFilesConflict) || len(result.NotRestored) != 1 || hostFileBody(t, file) != editor || hostFileBody(t, result.NotRestored[0].Previous) != proposalSettings {
		t.Fatalf("outside save or original lost: %+v, %v", result, err)
	}
}

func TestHostFilesPinStagedHelperLinks(t *testing.T) {
	pinHome(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, git := gitSettingsProject(t)
	putHostFile(t, repo, "programs/review.js", "// reviewed\n", 0644)
	point := func(to string) {
		t.Helper()
		if err := os.Symlink(to, filepath.Join(repo, "tools")); err != nil {
			t.Fatal(err)
		}
	}
	point("programs")
	git("add", "--", "tools")
	git("commit", "-qm", "linked helper")
	box := gitProposals(t, repo)
	putHostFile(t, box.Source(), ".mcp.json", reviewedServer, 0644)
	box.close()
	r := hostFileReview(t, repo)
	if len(r.Applicable()) != 1 {
		t.Fatalf("missing review: %+v", r)
	}
	for _, name := range []string{"other", "programs"} {
		if err := os.Remove(filepath.Join(repo, "tools")); err != nil {
			t.Fatal(err)
		}
		point(name)
		if name == "other" {
			git("add", "--", "tools")
		}
	}
	if _, err := r.Publish(t.Context()); !errors.Is(err, ErrHostFilesChanged) {
		t.Fatalf("staged link change: %v", err)
	}
}

// The same pathname can remain protected and acquire a different meaning to Git.
func TestHostFilesPreserveV1Drafts(t *testing.T) {
	repo := linkedHooksFixture(t)
	box := gitProposals(t, repo)
	m, err := readHostFilesManifest(repo, box.home, box.id)
	if err != nil || m.Version != 2 {
		t.Fatalf("new manifest: %d, %v", m.Version, err)
	}
	m.Version = 1
	if err := writeHostFilesManifest(filepath.Dir(box.Source()), m); err != nil {
		t.Fatal(err)
	}
	const hook = "tools/hooks/pre-commit"
	putHostFile(t, box.Source(), hook, "legacy\n", 0755)
	putHostFile(t, box.Source(), ".claude/settings.json", "{}\n", 0644)
	review := hostFileReview(t, repo)
	if len(review.Changes) != 2 || len(review.Applicable()) != 1 || review.Applicable()[0].Path != ".claude/settings.json" {
		t.Fatalf("v1 changes: %+v", review.Changes)
	}
	if _, err := review.Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := hostFileBody(t, filepath.Join(repo, hook)); got != "true\n" {
		t.Fatalf("hook changed: %q", got)
	}
	if got := hostFileBody(t, filepath.Join(box.Source(), hook)); got != "legacy\n" {
		t.Fatalf("lost draft: %q", got)
	}
	if got := hostFileBody(t, filepath.Join(repo, ".claude/settings.json")); got != "{}\n" {
		t.Fatalf("unrelated approval: %q", got)
	}
}

func TestHostFilesBindLinkedGitPurpose(t *testing.T) {
	for _, when := range []string{"admission", "review", "prepared", "staged", "same target", "second module"} {
		t.Run(when, func(t *testing.T) {
			repo := linkedHooksFixture(t)
			change := func() {
				hooks := filepath.Join(repo, ".git/hooks")
				if when == "second module" {
					module := filepath.Join(repo, ".git/modules/another")
					for _, dir := range []string{"objects", "refs"} {
						if err := os.MkdirAll(filepath.Join(module, dir), 0755); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.Symlink("../../../tools/hooks", filepath.Join(module, "hooks")); err != nil {
						t.Fatal(err)
					}
				} else if when == "same target" {
					if err := os.Symlink("../tools/./hooks", hooks+".new"); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(hooks+".new", hooks); err != nil {
						t.Fatal(err)
					}
					putHostFile(t, repo, "src/app.js", "saved\n", 0644)
				} else if err := os.Rename(hooks, filepath.Join(repo, ".git/info")); err != nil {
					t.Fatal(err)
				}
			}
			if when == "admission" {
				snapshot, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				change()
				box, err := prepareHostFiles(t.Context(), repo, snapshot, "claude", "")
				if box != nil {
					box.close()
				}
				if err == nil || !strings.Contains(err.Error(), "Git settings changed") {
					t.Fatalf("stale Git paths admitted: %v", err)
				}
				return
			}
			box := gitProposals(t, repo)
			const rel = "tools/hooks/pre-commit"
			putHostFile(t, box.Source(), rel, "updated\n", 0755)
			before := hostFileReview(t, repo)
			if len(before.Applicable()) != 1 {
				t.Fatalf("missing initial proposal: %v", before.Changes)
			}
			switch when {
			case "review", "same target", "second module":
				change()
			default:
				hostFilePublishStep = func(step string, _ *os.File, _ string) error {
					if step == when {
						change()
					}
					return nil
				}
				t.Cleanup(func() { hostFilePublishStep = nil })
			}
			_, err := before.Publish(t.Context())
			got := hostFileBody(t, filepath.Join(repo, rel))
			if when == "same target" {
				if err != nil || got != "updated\n" || hostFileBody(t, filepath.Join(repo, "src/app.js")) != "saved\n" {
					t.Fatalf("unrelated save: %q, %v", got, err)
				}
				return
			}
			if !errors.Is(err, ErrHostFilesChanged) || got != "true\n" {
				t.Fatalf("changed Git role: %q, %v", got, err)
			}
			now := hostFileReview(t, repo)
			if len(now.Changes) != 1 || now.Changes[0].Refused == "" || now.Changes[0].Diff != nil {
				t.Fatalf("changed Git role was allowed: %v", now.Changes)
			}
		})
	}
}

func TestHostFilesBindAdditionalGitUses(t *testing.T) {
	for _, file := range []string{".mcp.json", "tools/hooks/pre-commit"} {
		t.Run(file, func(t *testing.T) {
			repo := linkedHooksFixture(t)
			box := gitProposals(t, repo)
			putHostFile(t, box.Source(), file, "{}\n", 0644)
			before := hostFileReview(t, repo)
			if len(before.Applicable()) != 1 {
				t.Fatalf("initial review = %v", before.Changes)
			}
			putHostFile(t, repo, ".git/config", "[include]\n\tpath = ../.gitconfig\n[core]\n\tattributesFile = "+file+"\n", 0644)
			if _, err := before.Publish(t.Context()); !errors.Is(err, ErrHostFilesChanged) {
				t.Fatalf("new Git use did not invalidate review: %v", err)
			}
		})
	}
}

func TestHostFilesFoldedGitTargets(t *testing.T) {
	repo := gitHooksFixture(t, "[include]\n\tpath = ../tools/config\n\tpath = ../tools/missing\n")
	putHostFile(t, repo, "Tools/config", "[core]\n", 0644)
	if _, err := os.Stat(filepath.Join(repo, "tools/config")); errors.Is(err, os.ErrNotExist) {
		t.Skip("case-sensitive filesystem")
	}
	snapshot, err := captureFilesystemSnapshot(repo, fsfilter.Profile{Fold: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	box, err := prepareHostFiles(t.Context(), repo, snapshot, "claude", "")
	if err != nil || box == nil {
		t.Fatalf("folded target: %v, %v", box, err)
	}
	defer box.close()
	putHostFile(t, box.Source(), "Tools/config", "[core]\n\tbare = false\n", 0644)
	putHostFile(t, box.Source(), "Tools/missing", "[core]\n", 0644)
	review := hostFileReview(t, repo)
	if len(review.Applicable()) != 2 {
		t.Fatalf("folded proposals: %v", review.Changes)
	}
	if _, err := review.Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Only initialized stores name host settings. A group within modules can
// have any depth, and each linked worktree can have submodules of its own.
func TestLinkedStoreFiles(t *testing.T) {
	repo := gitHooksFixture(t, "[core]\n")
	link := func(name, target string) {
		t.Helper()
		file := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			t.Fatal(err)
		}
		rel, err := filepath.Rel(filepath.Dir(file), filepath.Join(repo, target))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(rel, file); err != nil {
			t.Fatal(err)
		}
	}
	module := ".git/modules/group/inner"
	linked := ".git/worktrees/side"
	child := linked + "/modules/sub"
	for _, store := range []string{module, child} {
		for _, mark := range []string{"objects", "refs"} {
			if err := os.MkdirAll(filepath.Join(repo, store, mark), 0755); err != nil {
				t.Fatal(err)
			}
		}
	}
	link(module+"/config", "settings/common")
	link(module+"/config.worktree", "links/current")
	link("links/current", "settings/module")
	link(linked+"/config.worktree", "settings/worktree")
	link(child+"/config.worktree", "future/child")
	link(child+"/hooks", "tools/hooks")
	link(module+"/info", "tools/info")
	link(linked+"/commondir", "links/common")
	link(".git/modules/empty/config", "tools/unused")
	link(".git/hooks/pre-commit", "tools/pre-commit")
	link(".git/hooks/commit-msg.sample", "src/app.go")
	putHostFile(t, repo, "src/app.go", "package app\n", 0644)
	putHostFile(t, repo, "settings/common", "[core]\n", 0644)
	putHostFile(t, repo, "settings/module", "[core]\n", 0644)
	putHostFile(t, repo, "settings/worktree", "[core]\n", 0644)
	putHostFile(t, repo, "tools/hooks/post-checkout", "exit 0\n", 0755)
	putHostFile(t, repo, "tools/pre-commit", "exit 0\n", 0755)
	putHostFile(t, repo, "tools/info/attributes", "", 0644)
	putHostFile(t, repo, "links/common", "../..\n", 0644)
	paths, unread := gitNamedIn(t, repo)
	if len(unread) != 0 || len(paths) != 7 {
		t.Errorf("linked Git inputs = %q, unread %q", paths, unread)
	}
	s, flags, reserved := snapshotFlags(t, repo, fsfilter.Profile{})
	for _, name := range []string{"links/current", "links/common", "tools/pre-commit", "settings/common", "settings/module", "settings/worktree"} {
		if flags[name]&fsfilter.ReadOnly == 0 {
			t.Errorf("missing file protection: %s", name)
		}
	}
	if reserved["future/child"] != fsfilter.ReadOnly || reserved["future"] != fsfilter.Folder ||
		flags["tools/hooks/post-checkout"]&fsfilter.Frozen == 0 || flags["tools/info/attributes"]&fsfilter.Frozen == 0 ||
		slices.Contains(s.claudePaths, "links/common") || reserved["tools/unused"] != 0 || flags["src/app.go"] != 0 {
		t.Errorf("incorrect linked directory or pointer policy: %v, %v", flags, reserved)
	}
	box := gitProposals(t, repo)
	putHostFile(t, box.Source(), "settings/module", "[core]\n\tbare = false\n", 0644)
	review := hostFileReview(t, repo)
	if len(review.Applicable()) != 1 {
		t.Fatalf("missing review for module setting: %v", review.Changes)
	}
	if err := os.Remove(filepath.Join(repo, module, "config.worktree")); err != nil {
		t.Fatal(err)
	}
	if _, err := review.Publish(t.Context()); err == nil {
		t.Fatal("accepted a stale module setting")
	}
	if got := hostFileBody(t, filepath.Join(repo, "settings/module")); got != "[core]\n" {
		t.Fatalf("changed host settings %q", got)
	}
	// The same Git purpose at the same destination in another worktree
	// cannot stand in for the module that originally requested the file.
	other := ".git/worktrees/second/config.worktree"
	link(other, "settings/module")
	if _, err := review.Publish(t.Context()); !errors.Is(err, ErrHostFilesChanged) {
		t.Fatalf("reassigned settings accepted: %v", err)
	}
	if err := os.Remove(filepath.Join(repo, other)); err != nil {
		t.Fatal(err)
	}
	link(module+"/config.worktree", "links/current")
	if result, err := hostFileReview(t, repo).Publish(t.Context()); err != nil || !slices.Equal(result.Published, []string{"settings/module"}) {
		t.Fatalf("publish = %+v, %v", result, err)
	}
}

func TestLinkedStoreDiscoveryIsSeparateFromProposalLimit(t *testing.T) {
	repo := gitHooksFixture(t, "[core]\n")
	group := filepath.Join(repo, ".git/modules/group")
	hooks := filepath.Join(repo, ".git/hooks")
	if err := os.MkdirAll(hooks, 0755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= maxHostFileCount; i++ {
		part := fmt.Sprintf("%04d", i)
		for _, mark := range gitFolderMarks {
			if err := os.MkdirAll(filepath.Join(group, part, mark), 0755); err != nil {
				t.Fatal(err)
			}
		}
		putHostFile(t, repo, ".git/hooks/"+part+".sample", "", 0644)
	}
	last := filepath.Join(group, fmt.Sprintf("%04d", maxHostFileCount))
	for file, target := range map[string]string{
		filepath.Join(last, "config.worktree"): "../../../../settings/module",
		filepath.Join(hooks, "pre-push"):       "../../tools/check",
	} {
		if err := os.Symlink(target, file); err != nil {
			t.Fatal(err)
		}
	}
	paths, unread := gitNamedIn(t, repo)
	if len(unread) != 0 || !slices.Equal(paths, []string{"settings settings/module", "hook tools/check"}) {
		t.Fatalf("late links = %v, unread %v", paths, unread)
	}
	_, _, reserved := snapshotFlags(t, repo, fsfilter.Profile{})
	if reserved["settings/module"] != fsfilter.ReadOnly || reserved["tools/check"] != fsfilter.ReadOnly {
		t.Fatal("expected both absent targets to be reserved")
	}
}

func TestLinkedHookReviewPastSampleLinks(t *testing.T) {
	repo := linkedHooksFixture(t)
	for i := 0; i <= maxGitHookLinks; i++ {
		file := filepath.Join(repo, "tools/hooks", fmt.Sprintf("a%03d.sample", i))
		if err := os.Symlink("pre-commit", file); err != nil {
			t.Fatal(err)
		}
	}
	const target = "tools/check"
	putHostFile(t, repo, target, "true\n", 0755)
	hook := filepath.Join(repo, "tools/hooks/pre-push")
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../check", hook); err != nil {
		t.Fatal(err)
	}
	_, flags, _ := snapshotFlags(t, repo, fsfilter.Profile{})
	if flags[target]&fsfilter.ReadOnly == 0 {
		t.Fatal("linked hook destination is writable")
	}
	if kind, ok := gitPathKind(currentGitPaths(repo), target); !ok || kind != hostsurface.GitHookFile {
		t.Errorf("hook purpose missing in approval: %q", kind)
	}
	box := gitProposals(t, repo)
	putHostFile(t, box.Source(), target, "true\ntrue\n", 0755)
	review := hostFileReview(t, repo)
	if result, err := review.Publish(t.Context()); err != nil || !slices.Equal(result.Published, []string{target}) {
		t.Fatalf("publish linked hook: %+v, %v, %+v", result, err, review.Changes)
	}
}

func TestHostFileApprovalFollowsPausedMerge(t *testing.T) {
	for _, phase := range []string{"preview", "renamed"} {
		t.Run(phase, func(t *testing.T) {
			pinHome(t)
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			repo, git := gitSettingsProject(t)
			git("switch", "-qc", "topic")
			putHostFile(t, repo, "outside", "topic\n", 0644)
			git("add", "outside")
			git("commit", "-qm", "unrelated change")
			git("switch", "-q", "main")
			box := gitProposals(t, repo)
			putHostFile(t, box.Source(), ".mcp.json", reviewedServer, 0644)
			box.close()
			r := hostFileReview(t, repo)
			if len(r.Applicable()) != 1 {
				t.Fatal(r.Changes)
			}
			pause := func() { git("merge", "--no-commit", "--no-ff", "topic") }
			if phase == "preview" {
				pause()
			} else {
				hostFilePublishStep = func(step string, _ *os.File, _ string) error {
					if step == "renamed" {
						pause()
					}
					return nil
				}
				t.Cleanup(func() { hostFilePublishStep = nil })
			}
			if _, err := r.Publish(t.Context()); !errors.Is(err, ErrHostFilesChanged) {
				t.Fatalf("old review reached a different Git operation: %v", err)
			}
			hostFilePublishStep = nil
			if _, err := os.Lstat(filepath.Join(repo, ".mcp.json")); !os.IsNotExist(err) {
				t.Fatalf("published while the checkout changed: %v", err)
			}
			current := hostFileReview(t, repo)
			if len(current.Applicable()) != 1 || current.Digest() == r.Digest() {
				t.Fatal("cannot review during merge")
			}
			if phase == "preview" {
				// Same incoming commit and branch, with a newer parent.
				git("merge", "--abort")
				git("commit", "-qm", "new parent", "--allow-empty")
				pause()
				if _, err := current.Publish(t.Context()); !errors.Is(err, ErrHostFilesChanged) {
					t.Fatalf("stale merge approval: %v", err)
				}
				git("merge", "--abort")
				putHostFile(t, repo, "outside", "main\n", 0644)
				git("add", "outside")
				git("commit", "-qm", "conflict")
				if _, err := gitrepo.RunPrinted(t, repo, "git merge --no-commit topic"); err == nil {
					t.Fatal("wanted a conflict")
				}
				current = hostFileReview(t, repo)
			}
			stages := func() string {
				t.Helper()
				out, err := forkspace.ObserveStaged(t.Context(), repo, false, "outside")
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			before := stages()
			putHostFile(t, repo, ".git/MERGE_MSG", "host edited the pending message\n", 0644)
			if _, err := current.Publish(t.Context()); !errors.Is(err, ErrHostFilesChanged) {
				t.Fatalf("old approval accepted a different merge message: %v", err)
			}
			current = hostFileReview(t, repo)
			if phase == "preview" && (!strings.Contains(before, " 2\toutside") || !strings.Contains(before, " 3\toutside")) {
				t.Fatalf("missing conflict stages: %q", before)
			}
			if len(current.Applicable()) != 1 {
				t.Fatal(current.Changes)
			}
			if _, err := current.Publish(t.Context()); err != nil {
				t.Fatal(err)
			}
			if stages() != before {
				t.Fatal("changed unrelated merge stages")
			}
			if hostFileBody(t, filepath.Join(repo, ".git/MERGE_MSG")) != "host edited the pending message\n" {
				t.Fatal("overwrote the pending host message")
			}
			git("merge", "--abort")
			if hostFileBody(t, filepath.Join(repo, ".mcp.json")) != reviewedServer {
				t.Fatal("lost approved settings")
			}
		})
	}
}

func TestLinkedStoreIncludesKeepTheirOrigin(t *testing.T) {
	repo := gitHooksFixture(t, "[core]\n")
	const work = ".git/worktrees/topic"
	const module = ".git/modules/group/child"
	for _, dir := range []string{module + "/objects", module + "/refs"} {
		if err := os.MkdirAll(filepath.Join(repo, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	putHostFile(t, repo, work+"/config.worktree", "[include]\n\tpath = ../../../shared/settings\n", 0644)
	putHostFile(t, repo, "outside-name", "[includeIf \"onbranch:future\"]\n\tpath = ../../../../shared/settings\n", 0644)
	if err := os.Symlink("../../../../outside-name", filepath.Join(repo, module, "config.worktree")); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, "shared/settings", "[include]\n\tpath = nested\n\tpath = missing\n[core]\n\thooksPath = own/hooks\n\thooksPath = "+filepath.Join(repo, "own/hooks")+"\n", 0644)
	putHostFile(t, repo, "shared/nested", "[project]\n\tkey = old\n", 0644)
	putHostFile(t, repo, "own/hooks/pre-commit", "source\n", 0644)
	_, notes := gitNamedIn(t, repo)
	if len(notes) > 0 {
		t.Fatalf("unexpected notes %v", notes)
	}
	found := currentGitPaths(repo)
	for _, name := range []string{"shared/settings", "shared/nested", "shared/missing"} {
		uses := gitUses(found, fsfilter.Profile{}, name)
		if len(uses) != 2 {
			t.Errorf("%s uses = %#v", name, uses)
		}
		for _, store := range []string{work, module} {
			if _, ok := uses[hostGitPath{Path: name, Origin: store, Kind: hostsurface.GitSettingsFile}]; !ok {
				t.Errorf("%s did not bind %s", store, name)
			}
		}
	}
	_, flags, reserved := snapshotFlags(t, repo, fsfilter.Profile{})
	if flags["shared/nested"]&fsfilter.ReadOnly == 0 || reserved["shared/missing"] != fsfilter.ReadOnly || flags["own/hooks/pre-commit"] != 0 {
		t.Fatal("expected protection only for the linked settings")
	}
	draft := gitProposals(t, repo)
	putHostFile(t, draft.Source(), "shared/nested", "[project]\n\tkey = new\n", 0644)
	review := hostFileReview(t, repo)
	if len(review.Applicable()) != 1 {
		t.Fatalf("review = %v", review.Changes)
	}
	if err := os.Remove(filepath.Join(repo, module, "config.worktree")); err != nil {
		t.Fatal(err)
	}
	if _, err := review.Publish(t.Context()); err == nil {
		t.Fatal("lost module use was accepted")
	}
	if got := hostFileBody(t, filepath.Join(repo, "shared/nested")); !strings.Contains(got, "old") {
		t.Error("changed settings after their origin changed")
	}
}

func TestInitializedModuleCommonIncludes(t *testing.T) {
	repo := gitHooksFixture(t, "[core]\n")
	store := func(dir, settings string) {
		for _, name := range []string{"objects", "refs"} {
			if err := os.MkdirAll(filepath.Join(repo, dir, name), 0755); err != nil {
				t.Fatal(err)
			}
		}
		putHostFile(t, repo, dir+"/config", settings, 0644)
	}
	for i := range 24 {
		store(fmt.Sprintf(".git/modules/ordinary%d", i), "[core]\n\tworktree = ../../../includes/lib\n[remote \"origin\"]\n\turl = ../includes/src\n")
	}
	const module = ".git/modules/team/lib"
	store(module, "[includeIf \"onbranch:later\"]\n\tpath = ../../../../settings/source\n")
	putHostFile(t, repo, module+"/config.worktree", "[include]\n\tpath = ../../../../settings/source\n", 0644)
	putHostFile(t, repo, "settings/source", "[include]\n\tpath = nested\n", 0644)
	putHostFile(t, repo, "settings/nested", "[project]\n\ttitle = host\n", 0644)
	const sibling = ".git/worktrees/second/modules/peer"
	store(sibling, "[include]\n\tpath = ../../../../../settings/peer\n")
	putHostFile(t, repo, ".git/modules/missing/config", "[include]\n\tpath = ../../../settings/unrelated\n", 0644)
	if _, notes := gitNamedIn(t, repo); len(notes) > 0 {
		t.Fatalf("ordinary modules displaced settings: %v", notes)
	}
	found := currentGitPaths(repo)
	uses := gitUses(found, fsfilter.Profile{}, "settings/nested")
	if len(uses) != 2 {
		t.Fatalf("expected common and worktree settings to count separately: %+v", uses)
	}
	_, flags, reserved := snapshotFlags(t, repo, fsfilter.Profile{})
	if flags["settings/nested"]&fsfilter.ReadOnly == 0 || reserved["settings/peer"] != fsfilter.ReadOnly || reserved["settings/unrelated"] != 0 {
		t.Fatal("incorrect include rules for initialized modules")
	}
	draft := gitProposals(t, repo)
	putHostFile(t, draft.Source(), "settings/nested", "[project]\n\ttitle = review\n", 0644)
	review := hostFileReview(t, repo)
	if len(review.Applicable()) != 1 {
		t.Fatalf("review = %v", review.Changes)
	}
	putHostFile(t, repo, module+"/config", "[core]\n\tbare = false\n", 0644)
	if _, err := review.Publish(t.Context()); err == nil {
		t.Fatal("worktree settings concealed the removal of a common include")
	}
	large := "#" + strings.Repeat("x", maxHostFileBytes-2) + "\n"
	for i := range maxGitIncludeFiles + 1 {
		store(fmt.Sprintf(".git/modules/large%d", i), large)
	}
	if _, notes := gitNamedIn(t, repo); len(notes) != 1 || !strings.Contains(notes[0], "module settings are too large") {
		t.Fatalf("unbounded module configs or ordinary modules consumed the includes budget: %v", notes)
	}
}

func TestLinkedCheckoutRelativeInputs(t *testing.T) {
	repo, git := gitrepo.NewCommitted(t)
	repo = realPath(t, repo)
	source, _ := gitrepo.NewCommitted(t)
	git("-c", "protocol.file.allow=always", "submodule", "add", "-q", "--name", "group/library", source, "vendor/lib")
	git("config", "extensions.worktreeConfig", "true")
	git("worktree", "add", "-q", "--detach", "local/side")
	git("-C", "local/side", "config", "--worktree", "core.excludesFile", "inputs/ignored")
	// The checkout-specific config reaches the same file first, but
	// its common use still applies to the registered side checkout.
	git("config", "include.path", "../settings/chain")
	git("config", "--worktree", "include.path", "../settings/shared")
	putHostFile(t, repo, "settings/chain", "[include]\n\tpath = shared\n", 0644)
	putHostFile(t, repo, "settings/shared", "[core]\n\tattributesFile = inputs/common\n", 0644)
	putHostFile(t, repo, "local/side/inputs/common", "*.foo coop-fixture=side\n", 0644)
	git("-C", "vendor/lib", "config", "include.path", "../../../../settings/module")
	putHostFile(t, repo, "settings/module", "[core]\n\texcludesFile = inputs/ignored\n\tattributesFile = inputs/attrs\n", 0644)
	putHostFile(t, repo, "vendor/lib/inputs/original", "*.foo coop-fixture=module\n", 0644)
	if err := os.Symlink("original", filepath.Join(repo, "vendor/lib/inputs/attrs")); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, "inputs/ignored", "ordinary\n", 0644)
	for _, base := range []string{"vendor/lib", "local/side"} {
		putHostFile(t, repo, base+"/inputs/ignored", "ignored-fixture\n", 0644)
		git("-C", base, "check-ignore", "-q", "ignored-fixture")
	}
	cmd := exec.Command("git", "-C", filepath.Join(repo, "vendor/lib"), "check-attr", "coop-fixture", "--", "file.foo")
	cmd.Env = gitrepo.Environ()
	if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "file.foo: coop-fixture: module" {
		t.Fatalf("module's own attributes = %s, %v", out, err)
	}
	if _, notes := gitNamedIn(t, repo); len(notes) != 0 {
		t.Fatalf("settings notes %v", notes)
	}
	_, flags, _ := snapshotFlags(t, repo, fsfilter.Profile{})
	for _, name := range []string{"vendor/lib/inputs/ignored", "vendor/lib/inputs/attrs", "vendor/lib/inputs/original", "local/side/inputs/ignored", "local/side/inputs/common"} {
		if flags[name]&fsfilter.ReadOnly == 0 {
			t.Errorf("missing %s", name)
		}
	}
	if flags["inputs/ignored"]&fsfilter.ReadOnly != 0 {
		t.Fatal("relative settings were resolved at the parent project")
	}
	draft := gitProposals(t, repo)
	putHostFile(t, draft.Source(), "vendor/lib/inputs/original", "*.foo coop-fixture=edited\n", 0644)
	review := hostFileReview(t, repo)
	if len(review.Applicable()) != 1 {
		t.Fatalf("review = %v", review.Changes)
	}
	putHostFile(t, repo, "vendor/lib/.git", "gitdir: ../../.git/modules/other\n", 0644)
	if _, err := review.Publish(t.Context()); err == nil {
		t.Fatal("published after module changed stores")
	}
}
