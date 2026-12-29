package scaffold

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/shadowpath"
)

// buildFolders are the folders a language's own tools write beside its manifest that work in a box
// only as a private folder (box.private).
var buildFolders = []struct{ name, lang, why string }{
	{".venv", "python", "A box cannot create a dot folder that Git ignores, so python3 -m venv .venv ends with Permission denied."},
	{"target", "rust", "Cargo hard-links the programs it builds, and co:op cannot copy a hard-linked file back to your checkout, so cargo build in a box ends with an error."},
}

// languageMarkers are the files that imply lang. A .tool-versions line does not: the language's own
// tools then write elsewhere.
func languageMarkers(lang string) []string {
	for _, st := range knownStacks {
		if st.lang == lang {
			return st.markers
		}
	}
	for _, l := range otherLanguages {
		if l.lang == lang {
			return l.markers
		}
	}
	return nil
}

// marksBuildFolder reports whether a file of this name implies a language with a build folder.
func marksBuildFolder(name string) bool {
	return slices.ContainsFunc(buildFolders, func(folder struct{ name, lang, why string }) bool {
		return slices.Contains(languageMarkers(folder.lang), name)
	})
}

// plainFolder is a folder path that reads the same in project.yaml, in a sentence and in a command. A
// box can name a folder, so setup lists no other.
var plainFolder = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*(/[A-Za-z0-9_][A-Za-z0-9._-]*)*$`)

// languageRoots are the folders of repo where lang's tools write, "" for the root: each folder with one
// of the markers, unless a folder above it builds it too. Most Python projects build at the top one;
// cargoRoots decides for Cargo, unless only the topmost crates are asked for. manifests are repo-relative.
func languageRoots(repo, lang string, manifests []string, topmost bool) []string {
	markers := languageMarkers(lang)
	var dirs, roots []string
	if slices.ContainsFunc(markers, func(name string) bool { return regularFile(repo, name) }) {
		if lang != "rust" {
			return []string{""}
		}
		dirs = append(dirs, "")
	}
	for _, manifest := range manifests {
		if slices.Contains(markers, path.Base(manifest)) {
			dirs = append(dirs, path.Dir(manifest))
		}
	}
	slices.Sort(dirs) // a folder comes before the ones inside it
	dirs = slices.Compact(dirs)
	if lang == "rust" {
		dirs = cargoRoots(repo, dirs)
	}
	for _, dir := range dirs {
		inside := (lang != "rust" || topmost) && slices.ContainsFunc(roots, func(root string) bool { return root == "" || strings.HasPrefix(dir, root+"/") })
		// A test's sample project is input, and one repository can hold hundreds.
		sample := slices.ContainsFunc(strings.Split(dir, "/"), func(name string) bool { return name == "testdata" || name == "fixtures" })
		if !inside && !sample && (dir == "" || plainFolder.MatchString(dir)) {
			roots = append(roots, dir)
		}
	}
	return roots
}

// cargoRoots are the ones of crates, folders of repo with a Cargo.toml, that Cargo builds in the
// crate's own target folder. A crate with a [workspace] table is a workspace of its own. Any other is
// built in the nearest workspace above it that does not exclude it, or on its own when there is none:
// a Cargo.toml above it with no [workspace] changes nothing.
func cargoRoots(repo string, crates []string) []string {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return nil
	}
	defer root.Close()
	manifests := map[string]cargoManifest{}
	for _, crate := range crates {
		manifests[crate] = readCargoManifest(root, crate)
	}
	return slices.DeleteFunc(slices.Clone(crates), func(crate string) bool {
		if manifests[crate].Workspace != nil {
			return false
		}
		for above := crate; above != ""; {
			if above = path.Dir(above); above == "." {
				above = ""
			}
			if m, ok := manifests[above]; ok && m.takes(strings.TrimPrefix(strings.TrimPrefix(crate, above), "/")) {
				return true
			}
		}
		return false
	})
}

// cargoManifest is what a Cargo.toml says about its workspace. broken is one that cannot be read, which
// stops Cargo in every folder below it too.
type cargoManifest struct {
	Workspace *struct {
		Members []string `toml:"members"`
		Exclude []string `toml:"exclude"`
	} `toml:"workspace"`
	broken bool
}

func readCargoManifest(root *os.Root, crate string) cargoManifest {
	var m cargoManifest
	name := path.Join(crate, "Cargo.toml")
	if data, err := readRegular(root, name, name); err != nil || toml.Unmarshal(data, &m) != nil {
		return cargoManifest{broken: true}
	}
	return m
}

// takes reports, as Cargo decides it, whether the crate in the folder rel below this manifest is built
// in its workspace, or in none because it is broken. A workspace leaves out a crate when exclude names
// the crate's folder or one above it, and members does not name one as it is written, with no pattern.
func (m cargoManifest) takes(rel string) bool {
	if m.Workspace == nil {
		return m.broken
	}
	named := func(list []string) bool {
		return slices.ContainsFunc(list, func(name string) bool {
			name = path.Clean(name)
			return name == "." || rel == name || strings.HasPrefix(rel, name+"/")
		})
	}
	return !named(m.Workspace.Exclude) || named(m.Workspace.Members)
}

// overlap reports whether two box.private folders are the same one, or one is inside the other.
// project.yaml refuses both together, and compares names as a Mac's disk does, ignoring letter case.
func overlap(a, b string) bool {
	a, b = strings.ToLower(a)+"/", strings.ToLower(b)+"/"
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

// privateFolderCandidates are the build folders this project's box needs private and a launch accepts
// so. A folder whose name is a link or a file, or that is hidden from the box, is left out: listing it
// would stop every box. When there are more than project.yaml takes, only those at the root are listed.
func privateFolderCandidates(repo string) []string {
	folders, err := SurveyFolders(repo)
	if err != nil {
		folders.Manifests = nil // setup itself reports a folder that changed during the walk
	}
	return buildFoldersOf(repo, folders.Manifests)
}

// buildFoldersOf is privateFolderCandidates for manifests as SurveyFolders finds them. Many crates can
// each build on their own below one that uses them, so when those are too many the topmost are tried.
func buildFoldersOf(repo string, manifests []string) []string {
	out, _ := listBuildFolders(repo, manifests, false)
	if len(out) <= project.MaxPrivateFolders {
		return out
	}
	out, atRoot := listBuildFolders(repo, manifests, true)
	if len(out) <= project.MaxPrivateFolders {
		return out
	}
	return atRoot
}

// listBuildFolders is every build folder, or one more than project.yaml takes, and the ones at the root.
func listBuildFolders(repo string, manifests []string, topmost bool) (out, atRoot []string) {
	hidden := shadowpath.NewDecider(repo)
	for _, folder := range buildFolders {
		for _, dir := range languageRoots(repo, folder.lang, manifests, topmost) {
			if dir != "" && len(out) > project.MaxPrivateFolders {
				continue // only the ones at the root are listed now
			}
			name := path.Join(dir, folder.name)
			if info, err := os.Lstat(filepath.Join(repo, filepath.FromSlash(name))); err == nil && !info.IsDir() || err != nil && !os.IsNotExist(err) {
				continue
			}
			if secret, err := hidden(name); secret || err != nil {
				continue
			}
			// Api and api are two folders on Linux, and project.yaml takes the build folder of one.
			if slices.ContainsFunc(out, func(have string) bool { return overlap(have, name) }) {
				continue
			}
			out = append(out, name)
			if dir == "" {
				atRoot = append(atRoot, name)
			}
		}
	}
	return out, atRoot
}

// neededPrivateFolders splits the candidates into the ones setup lists and the ones Git tracks files
// in. A box sees a private folder without the checkout's files, so Git there would report the tracked
// ones as deleted, and an agent could commit that.
func neededPrivateFolders(repo string) (needed, tracked []string, err error) {
	candidates := privateFolderCandidates(repo)
	if len(candidates) == 0 {
		return nil, nil, nil
	}
	if _, inGit, err := forkspace.RepositoryRoot(repo); err != nil {
		return nil, nil, err
	} else if !inGit {
		return candidates, nil, nil
	}
	for _, folder := range candidates {
		// Git may hold another spelling of the name, which is the same folder on a Mac.
		files, err := forkspace.GitOutput(repo, "ls-files", "-z", "--", ":(literal,icase)"+folder)
		if err != nil {
			return nil, nil, err
		}
		if files == "" {
			needed = append(needed, folder)
		} else {
			tracked = append(tracked, folder)
		}
	}
	return needed, tracked, nil
}

// MirrorTracked stages a stand-in file in the repository of a copy Mirror made, for each build folder
// that Git tracks files in at repo. The copy's repository starts empty, and setup reads this from Git.
func MirrorTracked(repo, dst string) error {
	_, tracked, err := neededPrivateFolders(repo)
	if err != nil {
		return err
	}
	for _, folder := range tracked {
		id, err := forkspace.GitOutErr(dst, "hash-object", "--stdin")
		if err != nil {
			return err
		}
		stage, err := forkspace.GitCommandWithIndex(context.Background(), dst, filepath.Join(dst, ".git", "index"),
			"update-index", "--add", "--cacheinfo", "100644,"+id+","+folder+"/tracked")
		if err != nil {
			return err
		}
		if err := forkspace.GitStalled(stage, stage.Run()); err != nil {
			return err
		}
	}
	return nil
}

// PrivateFolderNotices name the build folders the project's box needs private and its project.yaml does
// not list, each with the line to add, or with why setup does not list it. Setup lists them only in a
// file it writes.
func PrivateFolderNotices(repo string) []Notice {
	pj, err := project.Load(repo)
	if err != nil {
		return nil // every command that starts a box says what is wrong with the file
	}
	needed, tracked, err := neededPrivateFolders(repo)
	if err != nil {
		return nil // Git's own trouble, which setup and every launch report
	}
	// A listed folder inside this one, such as target/debug, or around it is the project's own choice,
	// and project.yaml refuses both.
	listed := func(folder string) bool {
		return slices.ContainsFunc(pj.Box.Private, func(have string) bool { return overlap(have, folder) })
	}
	why := func(folders []string) string {
		var out []string
		for _, folder := range buildFolders {
			if slices.ContainsFunc(folders, func(name string) bool { return path.Base(name) == folder.name }) {
				out = append(out, folder.why)
			}
		}
		return strings.Join(out, " ")
	}
	var notices []Notice
	for _, folder := range slices.DeleteFunc(tracked, listed) {
		notices = append(notices, Notice{
			Headline: "The box needs a private " + folder + " folder, but Git tracks files in it",
			Reason:   why([]string{folder}) + " In a private folder, a box would see the tracked files as deleted.",
			Action:   "Run git rm -r --cached " + folder + ", commit that, then run coop doctor for the line to add.",
		})
	}
	missing := slices.DeleteFunc(needed, listed)
	if len(missing) == 0 || len(missing)+len(pj.Box.Private) > project.MaxPrivateFolders {
		return notices // project.yaml refuses a longer list
	}
	last := len(missing) - 1
	names := missing[last]
	if last > 0 {
		names = strings.Join(missing[:last], ", ") + " and " + names
	}
	headline := "The box needs a private " + names + " folder"
	if len(missing) > 1 {
		headline = "The box needs private " + names + " folders"
	}
	action := "Add private: [" + strings.Join(missing, ", ") + "] under box in " + project.File + "."
	if _, err := os.Lstat(filepath.Join(repo, project.File)); err != nil {
		action = "Run coop init, which lists " + names + " under box.private in " + project.File + "."
	} else if len(pj.Box.Private) > 0 {
		action = "Add " + names + " to box.private in " + project.File + "."
	}
	return append(notices, Notice{Headline: headline, Reason: why(missing), Action: action})
}
