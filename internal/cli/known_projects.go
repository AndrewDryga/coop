package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/shadowpath"
)

// knownProject is one project Coop was run in: a small file of its own in Coop's private state, so
// two commands that finish together never write the same file.
type knownProject struct {
	Path   string    `json:"path"`
	UsedAt time.Time `json:"used_at"`
}

const (
	// knownProjectFresh is how long a project's record stands before a command writes it again,
	// so a burst of commands writes once and the order of use is still right to the minute.
	knownProjectFresh = time.Minute
	// knownProjectKept is how long the record of a folder that is gone is kept: a disk that is
	// not attached today is back tomorrow.
	knownProjectKept = 30 * 24 * time.Hour
	// knownProjectsScan bounds the listing; a real folder holds one file per project.
	knownProjectsScan = 4096
)

// projectCommands are the commands that work on the project they are run in. The others (login,
// usage, doctor, update, prompt…) are about this computer and say nothing of where they ran.
var projectCommands = []string{"run", "shell", "acp", "fork", "tasks", "backlog", "loop", "stop", "up", "down", "init", "approve", "net", "sign", "build", "status", "context"}

func knownProjectsDir() (string, error) {
	state, err := config.StateHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(state, "coop", "projects"), nil
}

func knownProjectFile(dir, repo string) string {
	sum := sha256.Sum256([]byte(repo))
	return filepath.Join(dir, hex.EncodeToString(sum[:])+".json")
}

// rememberProject records the project this command runs in, so `coop status --all-projects` can
// list it. It is a convenience: a command never fails or waits because the record could not be
// written. A fork's folder is not a project of its own, and the home folder never is one.
func rememberProject(override string) {
	var repo string
	if override != "" {
		resolved, err := box.ResolveRepo(override)
		if err != nil {
			return
		}
		repo = resolved
	} else {
		found, ok, err := box.FindRepo()
		if err != nil || !ok {
			return
		}
		repo = found
	}
	if !knownProjectFolder(repo) {
		return
	}
	dir, err := knownProjectsDir()
	if err != nil {
		return
	}
	file := knownProjectFile(dir, repo)
	if info, err := os.Stat(file); err == nil && time.Since(info.ModTime()) < knownProjectFresh {
		return
	}
	body, err := json.Marshal(knownProject{Path: repo, UsedAt: time.Now().UTC().Truncate(time.Second)})
	if err != nil || os.MkdirAll(dir, 0o700) != nil {
		return
	}
	_ = config.WriteFileAtomicMode(file, append(body, '\n'), 0o600)
}

// knownProjectFolder is whether a path is a project to list: the top of a Git repository, under
// the one name Coop itself resolves it to, that is neither a fork (<project>-forks/<name>) nor the
// home folder or above it. A folder later replaced by a link resolves elsewhere and is left out. A
// project that holds Coop's own folders is listed: only its launches are refused (CheckCoopFolders).
func knownProjectFolder(path string) bool {
	if !filepath.IsAbs(path) || strings.HasSuffix(filepath.Base(filepath.Dir(path)), forkspace.Suffix) {
		return false
	}
	if _, above := shadowpath.HomeOrAbove(path); above {
		return false
	}
	if resolved, err := box.ResolveRepo(path); err != nil || resolved != path {
		return false
	}
	root, ok, err := forkspace.RepositoryRoot(path)
	return err == nil && ok && root == path
}

// knownProjects lists the recorded projects that are still there, the most recently used first.
// A record whose folder has been gone for knownProjectKept is removed.
func knownProjects() []knownProject {
	dir, err := knownProjectsDir()
	if err != nil {
		return nil
	}
	folder, err := os.Open(dir)
	if err != nil {
		return nil
	}
	defer folder.Close()
	names, _ := folder.Readdirnames(knownProjectsScan)
	var found []knownProject
	for _, name := range names {
		file := filepath.Join(dir, name)
		body, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		var p knownProject
		// A record is trusted only under the name its own path gives it.
		if json.Unmarshal(body, &p) != nil || knownProjectFile(dir, p.Path) != file {
			continue
		}
		if !knownProjectFolder(p.Path) {
			if _, err := os.Stat(p.Path); os.IsNotExist(err) && time.Since(p.UsedAt) > knownProjectKept {
				_ = os.Remove(file)
			}
			continue
		}
		found = append(found, p)
	}
	slices.SortFunc(found, func(a, b knownProject) int {
		if c := b.UsedAt.Compare(a.UsedAt); c != 0 {
			return c
		}
		return strings.Compare(a.Path, b.Path)
	})
	return found
}
