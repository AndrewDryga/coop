package scaffold

import (
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"
)

// guidanceSources and ciSources are where a project keeps rules for its coding agents and contributors,
// and its CI checks. One with suffixes is a folder, searched below for files that end in one of them; it
// comes last, so a folder with many files leaves none of the others out.
var (
	guidanceSources = []docSource{{path: ".github/copilot-instructions.md"}, {path: "CONTRIBUTING.md"}, {path: ".cursor/rules", suffixes: []string{".mdc"}}}
	ciSources       = []docSource{{path: ".circleci/config.yml"}, {path: ".gitlab-ci.yml"}, {path: ".github/workflows", suffixes: []string{".yml", ".yaml"}}}
)

type docSource struct {
	path     string
	suffixes []string
}

const (
	// maxProjectDocs bounds each list ProjectDocs returns, and maxDocEntries what it looks at in one
	// folder tree. A box can fill these folders.
	maxProjectDocs = 100
	maxDocEntries  = 10000
)

// ProjectDocs lists the guidance and CI files a project has, for a setup agent to read and propose
// context.routes and a gate from. Setup itself does nothing with them. A list stops at maxProjectDocs.
func ProjectDocs(repo string) (guidance, ci []string) {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return nil, nil
	}
	defer root.Close()
	return projectDocs(root)
}

func projectDocs(root *os.Root) (guidance, ci []string) {
	return docsIn(root, guidanceSources), docsIn(root, ciSources)
}

func docsIn(root *os.Root, sources []docSource) []string {
	var out []string
	for _, source := range sources {
		if source.suffixes == nil {
			// A link that stays in the project counts: many projects link these to one file.
			if info, err := root.Stat(source.path); err == nil && info.Mode().IsRegular() {
				out = append(out, source.path)
			}
			continue
		}
		looked := 0
		var walk func(dir string)
		walk = func(dir string) {
			// The open never waits on a FIFO. It follows a link only for the folder itself, so a link
			// inside cannot lead the walk in a circle.
			folder, err := root.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
			if err != nil {
				return
			}
			entries, _ := folder.ReadDir(max(maxDocEntries-looked, 1))
			_ = folder.Close()
			looked += len(entries)
			slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
			for _, e := range entries {
				child := path.Join(dir, e.Name())
				switch {
				case len(out) >= maxProjectDocs:
					return
				case e.IsDir() && looked < maxDocEntries && len(child) < maxWalkPath:
					walk(child)
				case e.Type().IsRegular() && slices.ContainsFunc(source.suffixes, func(s string) bool { return strings.HasSuffix(e.Name(), s) }):
					out = append(out, child)
				}
			}
		}
		walk(source.path)
	}
	return out
}
