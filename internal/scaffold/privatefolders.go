package scaffold

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/shadowpath"
)

// buildFolders are the folders a language's own tools write at the project's root that work in a box
// only as a private folder (box.private). The names are fixed here: none comes from the project.
var buildFolders = []struct{ name, lang, why string }{
	{".venv", "python", "A box cannot create a dot folder that Git ignores, so python3 -m venv .venv ends with Permission denied."},
	{"target", "rust", "Cargo hard-links the programs it builds, and co:op cannot copy a hard-linked file back to your checkout, so cargo build in a box ends with an error."},
}

// markedAs reports a file at repo's root that implies lang. A .tool-versions line alone does not: the
// language's own tools then write elsewhere.
func markedAs(repo, lang string) bool {
	var markers []string
	for _, st := range knownStacks {
		if st.lang == lang {
			markers = st.markers
		}
	}
	for _, l := range otherLanguages {
		if l.lang == lang {
			markers = l.markers
		}
	}
	return slices.ContainsFunc(markers, func(name string) bool { return regularFile(repo, name) })
}

// privateFolderCandidates are the build folders this project's box needs private and a launch accepts
// so. A folder whose name is a link or a file, or that is hidden from the box, is left out: listing it
// would stop every box.
func privateFolderCandidates(repo string) []string {
	var out []string
	hidden := shadowpath.NewDecider(repo)
	for _, folder := range buildFolders {
		if !markedAs(repo, folder.lang) {
			continue
		}
		if info, err := os.Lstat(filepath.Join(repo, folder.name)); err == nil && !info.IsDir() || err != nil && !os.IsNotExist(err) {
			continue
		}
		if secret, err := hidden(folder.name); secret || err != nil {
			continue
		}
		out = append(out, folder.name)
	}
	return out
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
	// A listed folder inside this one, such as target/debug, is the project's own choice, and
	// project.yaml refuses both.
	listed := func(folder string) bool {
		return slices.ContainsFunc(pj.Box.Private, func(have string) bool {
			root, _, _ := strings.Cut(have, "/")
			return strings.EqualFold(root, folder)
		})
	}
	why := func(folders []string) string {
		var out []string
		for _, folder := range buildFolders {
			if slices.Contains(folders, folder.name) {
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
	if len(missing) == 0 {
		return notices
	}
	names := strings.Join(missing, " and ")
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
