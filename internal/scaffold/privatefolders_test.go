package scaffold

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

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
		"hidden by .coopignore":      {map[string]string{"Cargo.toml": "", ".coopignore": "target/\n"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			for rel, body := range tc.files {
				path := filepath.Join(repo, rel)
				var err error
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
