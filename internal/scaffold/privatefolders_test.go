package scaffold

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func manyCrates(n int) map[string]string {
	files := map[string]string{}
	for i := range n {
		files[fmt.Sprintf("crate%02d/Cargo.toml", i)] = ""
	}
	return files
}

// A project whose tools write a folder no box can share gets it as a private folder from setup, so the
// first build in a box works. A folder a launch would refuse to mount over is never listed.
func TestInitListsBuildFoldersAsPrivate(t *testing.T) {
	for name, tc := range map[string]struct {
		files map[string]string // a value ending in "/" makes a folder, one starting with "->" a link
		want  []string
	}{
		"rust":                       {map[string]string{"Cargo.toml": ""}, []string{"target"}},
		"rust built on the computer": {map[string]string{"Cargo.toml": "", "target": "/"}, []string{"target"}},
		"python":                     {map[string]string{"pyproject.toml": ""}, []string{".venv"}},
		"python and rust":            {map[string]string{"requirements.txt": "", "Cargo.toml": ""}, []string{".venv", "target"}},
		"a pinned language alone":    {map[string]string{".tool-versions": "python 3.12.4\nrust 1.92.0\n"}, nil},
		"a linked virtual env":       {map[string]string{"setup.py": "", ".venv": "->../env"}, nil},
		"no known language":          {map[string]string{"README.md": ""}, nil},
		"a linked folder":            {map[string]string{"Cargo.toml": "", "target": "->/tmp"}, nil},
		"a file in its place":        {map[string]string{"Cargo.toml": "", "target": "x"}, nil},
		"below the root":             {map[string]string{"package.json": "", "api/Cargo.toml": "", "ml/jobs/pyproject.toml": ""}, []string{"ml/jobs/.venv", "api/target"}},
		"a workspace below the root": {map[string]string{"api/Cargo.toml": "[workspace]\n", "api/crates/core/Cargo.toml": "", "worker/Cargo.toml": ""}, []string{"api/target", "worker/target"}},
		"a member of the root":       {map[string]string{"Cargo.toml": "[workspace]\n", "api/Cargo.toml": ""}, []string{"target"}},
		"a crate below a plain one":  {map[string]string{"Cargo.toml": "[package]\nname = \"x\"\n", "api/Cargo.toml": "", "api/fuzz/Cargo.toml": ""}, []string{"target", "api/target", "api/fuzz/target"}},
		"a workspace in a workspace": {map[string]string{"Cargo.toml": "[workspace]\n", "fuzz/Cargo.toml": "[package]\nname = \"fuzz\"\n[workspace]\n", "fuzz/sub/Cargo.toml": ""}, []string{"target", "fuzz/target"}},
		"a member below a plain one": {map[string]string{"Cargo.toml": "[workspace]\nmembers = [\"a/b\"]\n", "a/Cargo.toml": "", "a/b/Cargo.toml": ""}, []string{"target"}},
		"the root names itself":      {map[string]string{"Cargo.toml": "[workspace]\nmembers = [\".\"]\nexclude = [\"api\"]\n", "api/Cargo.toml": ""}, []string{"target"}},
		"a crate the root leaves out": {map[string]string{"Cargo.toml": "[workspace]\nmembers = [\"crates/*\"]\nexclude = [\"./fuzz/\", \"tools\"]\n", "fuzz/Cargo.toml": "[workspace]\n", "fuzz/sub/Cargo.toml": "", "crates/a/Cargo.toml": "", "tools/gen/Cargo.toml": "", "tools2/Cargo.toml": ""},
			[]string{"target", "fuzz/target", "tools/gen/target"}},
		"a member in a left out folder": {map[string]string{"Cargo.toml": "[workspace]\nmembers = [\"tools/a\", \"tools/*\"]\nexclude = [\"tools\"]\n", "tools/a/Cargo.toml": "", "tools/b/Cargo.toml": ""},
			[]string{"target", "tools/b/target"}},
		"left out below the root":     {map[string]string{"api/Cargo.toml": "[workspace]\nexclude = [\"fuzz\"]\n", "api/fuzz/Cargo.toml": "", "api/core/Cargo.toml": ""}, []string{"api/target", "api/fuzz/target"}},
		"a manifest that is not TOML": {map[string]string{"Cargo.toml": "[workspace\nexclude = [\"fuzz\"]\n", "fuzz/Cargo.toml": ""}, []string{"target"}},
		"a crate that names its workspace": {map[string]string{"core/Cargo.toml": "[workspace]\nmembers = [\"../cli\"]\n", "cli/Cargo.toml": "[package]\nname = \"cli\"\nworkspace = \"../core\"\n", "cli/gen/Cargo.toml": "", "web/Cargo.toml": "[package]\nname = \"web\"\n"},
			[]string{"core/target", "web/target"}},
		"a linked folder below":     {map[string]string{"api/Cargo.toml": "", "api/target": "->/tmp"}, nil},
		"a dependency's own":        {map[string]string{"node_modules/x/Cargo.toml": "", ".cache/Cargo.toml": ""}, nil},
		"a test's sample project":   {map[string]string{"testdata/a/Cargo.toml": "", "api/fixtures/setup.py": ""}, nil},
		"a name YAML would misread": {map[string]string{"a, b/Cargo.toml": "", "-x/setup.py": ""}, nil},
		"more than the file takes":  {manyCrates(project.MaxPrivateFolders + 1), nil},
		"too many below one":        {map[string]string{"ml/setup.py": "", "api/Cargo.toml": "", "api/*/Cargo.toml": ""}, []string{"ml/.venv", "api/target"}},
		"as many as the file takes": {manyCrates(2), []string{"crate00/target", "crate01/target"}},
		"hidden by .coopignore":     {map[string]string{"Cargo.toml": "", ".coopignore": "target/\n"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			if _, ok := tc.files["api/*/Cargo.toml"]; ok { // more crates than the file takes
				delete(tc.files, "api/*/Cargo.toml")
				for rel := range manyCrates(project.MaxPrivateFolders) {
					tc.files["api/"+rel] = ""
				}
			}
			for rel, body := range tc.files {
				path := filepath.Join(repo, rel)
				err := os.MkdirAll(filepath.Dir(path), 0o755)
				if err != nil {
					t.Fatal(err)
				}
				if target, link := strings.CutPrefix(body, "->"); link {
					err = os.Symlink(target, path)
				} else if body == "/" {
					err = os.Mkdir(path, 0o755)
				} else {
					err = os.WriteFile(path, []byte(body), 0o644)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			notices, err := Init(repo, "", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			pj, err := project.Load(repo)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(pj.Box.Private, tc.want) {
				t.Errorf("box.private = %v, want %v", pj.Box.Private, tc.want)
			}
			if len(notices) > 0 {
				t.Errorf("a new project got notices: %+v", notices)
			}
		})
	}
}

// Setup keeps a project.yaml that is there, so an existing project is told the line to add until the
// file has it.
func TestPrivateFolderNotices(t *testing.T) {
	repo := t.TempDir()
	write(t, repo, "Cargo.toml", "")
	write(t, repo, "Pipfile", "")
	write(t, repo, project.File, "box: {}\n")
	if got := PrivateFolderNotices(repo); len(got) != 1 || got[0].Headline != "The box needs private .venv and target folders" ||
		got[0].Action != "Add private: [.venv, target] under box in .agent/project.yaml." {
		t.Errorf("two folders missing: %+v", got)
	}
	write(t, repo, "api/Cargo.toml", "") // the root's own Cargo.toml comes first
	if err := os.Remove(filepath.Join(repo, "Cargo.toml")); err != nil {
		t.Fatal(err)
	}
	for private, want := range map[string]string{
		"[.venv]":                   "Add api/target to box.private in .agent/project.yaml.",
		"[.venv, api]":              "",
		"[.venv, API/Target/debug]": "",
		"[.venv, a, b, c, d, e, f, g, h, i, j, k, l, m, n, o]": "", // full
	} {
		write(t, repo, project.File, "box:\n  private: "+private+"\n")
		got := ""
		for _, notice := range PrivateFolderNotices(repo) {
			got += notice.Action
		}
		if got != want {
			t.Errorf("private %s: action = %q, want %q", private, got, want)
		}
	}
	const box = "box:\n  egress: filtered\n"
	for name, tc := range map[string]struct {
		yaml, want string // want is the action, "" for no notice
	}{
		"no list":            {box, "Add private: [target] under box in .agent/project.yaml."},
		"another folder":     {box + "  private: [node_modules]\n", "Add target to box.private in .agent/project.yaml."},
		"listed":             {box + "  private: [node_modules, target]\n", ""},
		"a folder inside it": {box + "  private: [target/debug]\n", ""},
		"not YAML":           {"box: [\n", ""},
		"no file":            {"", "Run coop init, which lists target under box.private in .agent/project.yaml."},
	} {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			write(t, repo, "Cargo.toml", "")
			if tc.yaml != "" {
				write(t, repo, project.File, tc.yaml)
			}
			got := ""
			for _, notice := range PrivateFolderNotices(repo) {
				got += notice.Action
			}
			if got != tc.want {
				t.Errorf("action = %q, want %q", got, tc.want)
			}
		})
	}
}

// A private folder hides the checkout's own files from the box, where Git would report tracked ones as
// deleted. Setup leaves such a folder out and says so, on a preview's copy of the project too.
func TestInitLeavesATrackedBuildFolderShared(t *testing.T) {
	repo, git := gitrepo.New(t)
	mirror, _ := gitrepo.New(t)
	write(t, repo, "Cargo.toml", "")
	write(t, mirror, "Cargo.toml", "")
	write(t, repo, "target/fixture.txt", "kept")
	git("add", "-f", "target/fixture.txt")
	if err := MirrorTracked(repo, mirror); err != nil {
		t.Fatal(err)
	}
	for name, dir := range map[string]string{"project": repo, "preview": mirror} {
		notices, err := Init(dir, "", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		pj, err := project.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(pj.Box.Private) != 0 {
			t.Errorf("%s: box.private = %v, want none", name, pj.Box.Private)
		}
		if len(notices) != 1 || notices[0].Headline != "The box needs a private target folder, but Git tracks files in it" {
			t.Errorf("%s: notices = %+v", name, notices)
		}
	}
	// Once Git no longer tracks them, the project gets the line to add.
	git("rm", "-r", "-q", "--cached", "target")
	if got := PrivateFolderNotices(repo); len(got) != 1 || !strings.HasPrefix(got[0].Action, "Add private: [target]") {
		t.Errorf("after git rm --cached: %+v", got)
	}
}

// The preview runs setup on a copy of the project, which must hold the files that decide the list.
func TestPreviewListsBuildFoldersBelowTheRoot(t *testing.T) {
	repo, mirror := t.TempDir(), t.TempDir()
	write(t, repo, "services/api/Cargo.toml", "")
	if err := Mirror(repo, mirror); err != nil {
		t.Fatal(err)
	}
	if got := privateFolderCandidates(mirror); !slices.Equal(got, []string{"services/api/target"}) {
		t.Errorf("the copy lists %v, want services/api/target", got)
	}
}

// A box can make any number of manifests. co:op reads the topmost ones, and none of a test's samples.
func TestCargoRootsReadsABoundedNumberOfManifests(t *testing.T) {
	repo := t.TempDir()
	write(t, repo, "Cargo.toml", "[workspace]\n")
	manifests := []string{"b/deep/Cargo.toml", "z/Cargo.toml"}
	for i := range maxCargoRead {
		sample := fmt.Sprintf("a/testdata/%03d/Cargo.toml", i)
		write(t, repo, sample, "[workspace]\n")
		manifests = append(manifests, sample)
	}
	for _, crate := range []string{"b/deep", "z"} {
		write(t, repo, crate+"/Cargo.toml", "[workspace]\n")
	}
	if got, want := buildFoldersOf(repo, manifests), []string{"target", "b/deep/target", "z/target"}; !slices.Equal(got, want) {
		t.Errorf("beside many samples: folders = %v, want %v", got, want)
	}
	for i := range maxCargoRead - 2 {
		member := fmt.Sprintf("m%03d/Cargo.toml", i)
		write(t, repo, member, "")
		manifests = append(manifests, member)
	}
	if got, want := buildFoldersOf(repo, manifests), []string{"target", "z/target"}; !slices.Equal(got, want) {
		t.Errorf("one manifest too many: folders = %v, want %v", got, want)
	}
}

// Two folders can differ only by letter case on Linux. project.yaml refuses names that do, or a folder
// inside another, so setup lists one of them and the file stays readable.
func TestBuildFoldersOfListsNoNameTwice(t *testing.T) {
	repo := t.TempDir()
	got := buildFoldersOf(repo, []string{"Api/Cargo.toml", "Target/setup.py", "api/Cargo.toml", "target/web/setup.py", "worker/Cargo.toml"})
	if want := []string{"Target/.venv", "target/web/.venv", "Api/target", "worker/target"}; !slices.Equal(got, want) {
		t.Errorf("folders = %v, want %v", got, want)
	}
	if err := project.NormalizePrivate(slices.Clone(got)); err != nil {
		t.Errorf("project.yaml refuses the list: %v", err)
	}
	// A folder named like Cargo's own holds a Python project: its virtual environment is inside target.
	write(t, repo, "Cargo.toml", "")
	if got := buildFoldersOf(repo, []string{"Target/setup.py"}); project.NormalizePrivate(slices.Clone(got)) != nil || len(got) != 1 {
		t.Errorf("a folder inside another: %v", got)
	}
}
