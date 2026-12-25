package box

import (
	"bytes"
	"context"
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

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/safefile"
	"github.com/AndrewDryga/coop/internal/skills"
	"github.com/AndrewDryga/coop/internal/ui"
)

// The skill library holds the person's own skills and the projects that get each one. It is one file in
// co:op's config root, which no box mounts, so a skill and who gets it change together and a repository
// can never give itself a skill. A box gets copies in its agent's home, and edits there end with the box.
const (
	skillLibraryFile     = "skills.json"
	skillLibraryVersion  = 1
	maxSkillLibraryBytes = 32 << 20
	maxLibrarySkills     = 200
	maxListedSkills      = 200 // of one project
)

// ErrSkillsChanged says the library is not the one the form was drawn from.
var ErrSkillsChanged = errors.New("your skills changed since you opened this")

type skillLibrary struct {
	Version int                     `json:"version"`
	Skills  map[string]LibrarySkill `json:"skills"`
}

// LibrarySkill is one skill of the library.
type LibrarySkill struct {
	Files    skills.Files `json:"files"`
	Source   *SkillSource `json:"source,omitempty"`
	All      bool         `json:"all"`
	Projects []string     `json:"projects"` // the projects that get it when All is false
}

// SkillSource is where a skill was imported from, and the exact version.
type SkillSource struct {
	Address string `json:"address"`
	Path    string `json:"path"`
	Commit  string `json:"commit,omitempty"`
	Digest  string `json:"digest"` // of the files as imported, so an edit since shows
}

func skillLibraryPath(cfg *config.Config) string { return filepath.Join(cfg.BoxHome, skillLibraryFile) }

// ReadSkillLibrary returns the skills by name and the digest a later change must name.
func ReadSkillLibrary(cfg *config.Config) (map[string]LibrarySkill, string, error) {
	at := skillLibraryPath(cfg)
	record := skillLibrary{}
	data, err := readSharingRecord(at, maxSkillLibraryBytes, &record)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	if data == nil {
		return map[string]LibrarySkill{}, digest, nil
	}
	if record.Version != skillLibraryVersion {
		return nil, "", fmt.Errorf("%s: version %d is not one this co:op reads", at, record.Version)
	}
	if record.Skills == nil {
		return nil, "", fmt.Errorf("%s has no list of skills", at)
	}
	for name, skill := range record.Skills {
		if err := skills.CheckName(name); err != nil {
			return nil, "", fmt.Errorf("%s: %w", at, err)
		}
		if err := skill.Files.Check(); err != nil {
			return nil, "", fmt.Errorf("%s: %s: %w", at, name, err)
		}
	}
	return record.Skills, digest, nil
}

func changeSkillLibrary(cfg *config.Config, digest string, change func(map[string]LibrarySkill) error) error {
	if err := config.EnsurePrivateDir(cfg.BoxHome); err != nil {
		return err
	}
	at := skillLibraryPath(cfg)
	return config.WithLock(at, func() error {
		library, now, err := ReadSkillLibrary(cfg)
		if err != nil {
			return err
		}
		if now != digest {
			return ErrSkillsChanged
		}
		if err := change(library); err != nil {
			return err
		}
		if len(library) > maxLibrarySkills {
			return fmt.Errorf("co:op keeps at most %d skills", maxLibrarySkills)
		}
		for name, skill := range library {
			if err := skill.Files.Check(); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		data, err := json.MarshalIndent(skillLibrary{Version: skillLibraryVersion, Skills: library}, "", " ")
		if err != nil {
			return err
		}
		if len(data) >= maxSkillLibraryBytes {
			return errors.New("your skills would take more than 32 MiB; delete one first")
		}
		return config.WriteFileAtomicMode(at, append(data, '\n'), 0o600)
	})
}

// freeSkillName refuses a name another skill has on a disk that ignores case.
func freeSkillName(library map[string]LibrarySkill, name string) error {
	if err := skills.CheckName(name); err != nil {
		return err
	}
	for other := range library {
		if strings.EqualFold(other, name) {
			return fmt.Errorf("a skill named %s already exists", other)
		}
	}
	return nil
}

// SkillChange is what the app's form saves.
type SkillChange struct {
	Digest   string
	New      bool
	Name     string
	When     *string // nil keeps both texts
	Body     string
	Add      []string // files of this computer to copy in, each under its own name
	Remove   []string // files of the skill to take out
	All      bool
	Projects []string
}

// SaveSkill adds a skill or changes one.
func SaveSkill(cfg *config.Config, change SkillChange) error {
	projects, err := skillProjects(change.All, change.Projects)
	if err != nil {
		return err
	}
	added := skills.Files{}
	for _, from := range change.Add {
		name := filepath.Base(from)
		if strings.EqualFold(name, skills.Main) {
			return errors.New("the skill already has its " + skills.Main)
		}
		file, err := readSkillFile(from)
		if err != nil {
			return fmt.Errorf("%s could not be read: %w", name, err)
		}
		if _, twice := added[name]; twice {
			return fmt.Errorf("two of the files are named %s", name)
		}
		added[name] = file
	}
	return changeSkillLibrary(cfg, change.Digest, func(library map[string]LibrarySkill) error {
		skill, some := library[change.Name]
		switch {
		case change.New:
			if err := freeSkillName(library, change.Name); err != nil {
				return err
			}
			skill = LibrarySkill{Files: skills.Files{}}
			if change.When == nil {
				return errors.New("write the skill's instructions")
			}
		case !some:
			return ErrSkillsChanged
		}
		if change.When != nil {
			if err := skill.Files.SetText(change.Name, *change.When, change.Body); err != nil {
				return err
			}
		}
		for _, name := range change.Remove {
			if name == skills.Main {
				return errors.New("a skill needs its " + skills.Main)
			}
			delete(skill.Files, name)
		}
		maps.Copy(skill.Files, added)
		skill.All, skill.Projects = change.All, projects
		library[change.Name] = skill
		return nil
	})
}

func skillProjects(all bool, folders []string) ([]string, error) {
	if all {
		return []string{}, nil
	}
	return sharedProjects("a skill", folders)
}

func readSkillFile(from string) (skills.File, error) {
	if !filepath.IsAbs(from) {
		return skills.File{}, errors.New("it is not a full path")
	}
	file, err := os.OpenFile(from, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return skills.File{}, errors.New("co:op cannot open it")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return skills.File{}, errors.New("it is not a file")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxOwnAgentFileBytes+1))
	if err != nil {
		return skills.File{}, errors.New("co:op cannot read it")
	}
	if len(data) > maxOwnAgentFileBytes {
		return skills.File{}, errors.New("it is larger than 1 MiB")
	}
	return skills.File{Data: data, Executable: info.Mode()&0o111 != 0}, nil
}

// DeleteSkill takes a skill out of the library, so no box gets it any more.
func DeleteSkill(cfg *config.Config, name, digest string) error {
	return changeSkillLibrary(cfg, digest, func(library map[string]LibrarySkill) error {
		if _, some := library[name]; !some {
			return ErrSkillsChanged
		}
		delete(library, name)
		return nil
	})
}

// SkillPick is one skill the person read and chose: the digest names the files they were shown.
type SkillPick struct {
	Path   string `json:"path"`
	Name   string `json:"name"`
	Digest string `json:"digest"`
}

// ImportSkills adds the picked skills of address at the version they were shown at. It reads them again,
// and imports nothing when one is no longer what the person read.
func ImportSkills(ctx context.Context, cfg *config.Config, digest, address, commit string, picks []SkillPick, all bool, folders []string) error {
	projects, err := skillProjects(all, folders)
	if err != nil {
		return err
	}
	chosen, err := pickSkills(ctx, address, commit, picks)
	if err != nil {
		return err
	}
	return changeSkillLibrary(cfg, digest, func(library map[string]LibrarySkill) error {
		for i, pick := range picks {
			if err := freeSkillName(library, pick.Name); err != nil {
				return err
			}
			library[pick.Name] = LibrarySkill{Files: chosen[i], All: all, Projects: projects,
				Source: &SkillSource{Address: address, Path: pick.Path, Commit: commit, Digest: pick.Digest}}
		}
		return nil
	})
}

// UpdateSkill replaces an imported skill with the version of it the person was shown.
func UpdateSkill(ctx context.Context, cfg *config.Config, digest, name, commit, shown string) error {
	library, _, err := ReadSkillLibrary(cfg)
	if err != nil {
		return err
	}
	source := library[name].Source
	if source == nil {
		return ErrSkillsChanged
	}
	chosen, err := pickSkills(ctx, source.Address, commit, []SkillPick{{Path: source.Path, Name: name, Digest: shown}})
	if err != nil {
		return err
	}
	return changeSkillLibrary(cfg, digest, func(library map[string]LibrarySkill) error {
		skill, some := library[name]
		if !some || skill.Source == nil || skill.Source.Address != source.Address || skill.Source.Path != source.Path {
			return ErrSkillsChanged
		}
		skill.Files, skill.Source = chosen[0], &SkillSource{Address: source.Address, Path: source.Path, Commit: commit, Digest: shown}
		library[name] = skill
		return nil
	})
}

func pickSkills(ctx context.Context, address, commit string, picks []SkillPick) ([]skills.Files, error) {
	if len(picks) == 0 {
		return nil, errors.New("choose at least one skill")
	}
	var folders []string
	for _, pick := range picks {
		folders = append(folders, pick.Path)
	}
	fetched, err := skills.FetchAt(ctx, address, commit, folders)
	if err != nil {
		return nil, err
	}
	var out []skills.Files
	for _, pick := range picks {
		at := slices.IndexFunc(fetched.Skills, func(s skills.Found) bool { return s.Path == pick.Path })
		if at < 0 || fetched.Skills[at].Err != nil || fetched.Skills[at].Files.Digest() != pick.Digest {
			return nil, fmt.Errorf("%s is not what you were shown any more; look at the address again", pick.Name)
		}
		out = append(out, fetched.Skills[at].Files)
	}
	return out, nil
}

// ProjectSkill is a skill a repository keeps for itself.
type ProjectSkill struct {
	Name string
	When string
}

// projectSkillsSource is the folder a repository keeps its shared skills in, "" when it has none.
func projectSkillsSource(sources *repositorySources) string {
	for _, candidate := range append([]string{filepath.Join(".agent", "skills")}, agents.EstablishedSkillsSources()...) {
		if some, err := sources.exists(candidate, true); err == nil && some {
			return candidate
		}
	}
	return ""
}

// ProjectSkills lists the skills repo keeps for itself. One that cannot be read is left out.
func ProjectSkills(repo string) ([]ProjectSkill, error) {
	sources, err := openRepositorySources(repo)
	if err != nil {
		return nil, err
	}
	defer sources.Close()
	from := projectSkillsSource(sources)
	if from == "" {
		return []ProjectSkill{}, nil
	}
	tree, _, err := sources.openTree(from)
	if err != nil {
		return nil, err
	}
	defer tree.Close()
	entries, err := tree.ReadDir(maxListedSkills)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	out := []ProjectSkill{}
	for _, entry := range entries {
		if skills.CheckName(entry.Name()) != nil {
			continue
		}
		data, err := sources.readFile(filepath.Join(from, entry.Name(), skills.Main))
		if err != nil {
			continue
		}
		when, _, _ := skills.Files{skills.Main: {Data: data}}.Text()
		out = append(out, ProjectSkill{Name: entry.Name(), When: when})
	}
	slices.SortFunc(out, func(a, b ProjectSkill) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// ReadProjectSkill reads one of repo's own skills in full. A file the box would not see stays out.
func ReadProjectSkill(cfg *config.Config, repo, name string) (skills.Files, error) {
	if err := skills.CheckName(name); err != nil {
		return nil, err
	}
	sources, err := openRepositorySources(repo)
	if err != nil {
		return nil, err
	}
	defer sources.Close()
	from := projectSkillsSource(sources)
	if from == "" {
		return nil, errors.New("the project has no skills")
	}
	tree, policy, err := sources.openTree(filepath.Join(from, name))
	if err != nil {
		return nil, fmt.Errorf("the project has no skill named %s", name)
	}
	defer tree.Close()
	private, err := config.PrivateRunfiles(cfg)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(private, "coop-skill-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if err := copySourceTree(dir, tree, policy, nil); err != nil {
		return nil, err
	}
	return readSkillFolder(dir)
}

func readSkillFolder(dir string) (skills.Files, error) {
	root, err := safefile.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	files := skills.Files{}
	var visit func(*os.File, string) error
	visit = func(folder *os.File, prefix string) error {
		entries, err := folder.ReadDir(maxOwnAgentFiles + 1)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if len(files)+len(entries) > maxOwnAgentFiles {
			return errors.New("the skill has too many files")
		}
		for _, entry := range entries {
			inside := path.Join(prefix, entry.Name())
			if entry.IsDir() {
				if strings.Count(inside, "/") > maxHostFileDepth {
					return errors.New("the skill's folders are too deep")
				}
				child, err := safefile.OpenDir(folder, entry.Name())
				if err != nil {
					return err
				}
				err = visit(child, inside)
				child.Close()
				if err != nil {
					return err
				}
				continue
			}
			file, err := readPersonalFile(folder, entry.Name(), maxOwnAgentFileBytes)
			if err != nil {
				return fmt.Errorf("%.80q could not be read", inside)
			}
			files[inside] = skills.File(file)
		}
		return nil
	}
	if err := visit(root, ""); err != nil {
		return nil, err
	}
	return files, files.Check()
}

// EditProjectSkill changes the two texts of one of repo's own skills in its SKILL.md, when the skill is
// still what the person was shown. The new file is written where no box can reach it and renamed into
// place, as an approved host file is.
func EditProjectSkill(cfg *config.Config, repo, name, shown, when, body string) error {
	files, err := ReadProjectSkill(cfg, repo, name)
	if err != nil {
		return err
	}
	if files.Digest() != shown {
		return ErrSkillsChanged
	}
	was := files[skills.Main].Data
	if err := files.SetText(name, when, body); err != nil {
		return err
	}
	if err := files.Check(); err != nil {
		return err
	}
	data := files[skills.Main].Data
	if bytes.Equal(data, was) {
		return nil
	}
	sources, err := openRepositorySources(repo)
	if err != nil {
		return err
	}
	defer sources.Close()
	folder, err := sources.resolveSource(filepath.Join(projectSkillsSource(sources), name))
	if err != nil {
		return err
	}
	home, err := hostFilesHome(sources.path)
	if err != nil {
		return err
	}
	// Held open: a box that moves another folder into its place changes neither the check nor the write.
	dir, err := safefile.OpenDir(sources.dir, folder)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return withHostFilesLock(context.Background(), home, func() error {
		// The folders on the way are recorded first, so the file is written only while they are the same ones.
		parents := make(hostFileParents)
		for _, at := range []string{filepath.ToSlash(folder), publishDir} {
			found, err := parents.walk(sources.dir, at, recordParent)
			if err != nil {
				return err
			}
			if found != nil {
				_ = found.Close()
			}
		}
		if err := parents.verifyDir(sources.dir, filepath.ToSlash(folder), dir); err != nil {
			return ErrSkillsChanged
		}
		staging := &hostFileStaging{parents: parents, root: sources.dir}
		defer staging.close()
		stage, err := staging.open()
		if err != nil {
			return err
		}
		now := readHostFile(dir, skills.Main)
		if !now.exists || now.problem != "" || !bytes.Equal(now.data, was) {
			return ErrSkillsChanged
		}
		same := func() bool {
			again := readHostFile(dir, skills.Main)
			return again.exists && again.problem == "" && again.mode == now.mode && bytes.Equal(again.data, was)
		}
		check := func(step string, at *os.File, file string) error {
			if err := publishStep(step, at, file); err != nil {
				return err
			}
			if step == "staged" && !same() {
				return ErrSkillsChanged
			}
			return nil
		}
		err = replaceFileAt(sources.dir, stage, staging, path.Join(filepath.ToSlash(folder), skills.Main), data, now.mode, hostFileInstall{expected: now.sha256, expectedMode: now.mode, step: check})
		// Only a deletion we made permits restoring the prior version.
		if errors.Is(err, errHostFileRemoved) {
			if restore := replaceFileAt(dir, stage, nil, skills.Main, was, now.mode, hostFileInstall{create: true}); restore != nil {
				// An editor may already have filled the slot. Never overwrite
				// that save just to recover the earlier text.
				backup, saveErr := os.CreateTemp(home, "previous-skill-*.md")
				if saveErr != nil {
					return errors.Join(err, restore, saveErr)
				}
				_, saveErr = backup.Write(was)
				if saveErr = errors.Join(saveErr, backup.Close()); saveErr != nil {
					return errors.Join(err, restore, saveErr)
				}
				return fmt.Errorf("could not restore the skill, previous text saved in %s: %w", backup.Name(), errors.Join(err, restore))
			}
		}
		if errors.Is(err, ErrHostFilesChanged) {
			return errors.Join(ErrSkillsChanged, err)
		}
		return err
	})
}

// ShareProjectSkill copies one of repo's own skills into the library, when it is still what the person
// was shown.
func ShareProjectSkill(cfg *config.Config, digest, repo, name, shown string, all bool, folders []string) error {
	projects, err := skillProjects(all, folders)
	if err != nil {
		return err
	}
	files, err := ReadProjectSkill(cfg, repo, name)
	if err != nil {
		return err
	}
	if files.Digest() != shown {
		return ErrSkillsChanged
	}
	return changeSkillLibrary(cfg, digest, func(library map[string]LibrarySkill) error {
		if err := freeSkillName(library, name); err != nil {
			return err
		}
		library[name] = LibrarySkill{Files: files, All: all, Projects: projects}
		return nil
	})
}

// runSkills are the library's skills one run gives its agents.
type runSkills struct {
	repo  string
	files map[string]skills.Files
}

// librarySkills picks the skills repo gets. A library that cannot be read, or that the box could
// change, gives none and says so: a skill never stops a run. A controller job brings its own setup,
// and a sign-in or a format correction needs no skill.
func librarySkills(cfg *config.Config, spec RunSpec, repo string) runSkills {
	out := runSkills{repo: spec.Repo}
	if spec.ControllerJob || spec.Login || spec.FormatCorrection || !spec.Homes {
		return out
	}
	none := func(err error) runSkills {
		ui.Warn("skills: %s; this run starts without the skills you share between projects", ui.SafeInline(firstErrorLine(err)))
		return out
	}
	library, _, err := ReadSkillLibrary(cfg)
	if err != nil {
		return none(err)
	}
	if len(library) == 0 {
		return out
	}
	at := skillLibraryPath(cfg)
	for _, mount := range mountedWritables(cfg, spec) {
		if pathContains(mount.Host, at) {
			return none(fmt.Errorf("the box mounts %s, which holds %s", mount.Host, at))
		}
	}
	project, err := secretProject(repo)
	if err != nil {
		return none(err)
	}
	out.files = map[string]skills.Files{}
	for name, skill := range library {
		if skill.All || slices.Contains(skill.Projects, project) {
			out.files[name] = skill.Files
		}
	}
	return out
}

// add copies the skills into dir, a launch copy of an agent's skills folder, and names the ones it
// added. A skill dir already has wins, and so does one of the repository's own folder for that agent.
// What cannot be added is left out with a warning: a skill never stops a run.
func (r runSkills) add(dir, agent string) []string {
	if len(r.files) == 0 {
		return nil
	}
	without := func(what string, err error) {
		ui.Warn("skills: %s; this run starts without %s", ui.SafeInline(firstErrorLine(err)), what)
	}
	const all = "the skills you share between projects"
	entries, err := os.ReadDir(dir)
	if err != nil {
		without(all, err)
		return nil
	}
	taken := map[string]bool{}
	for _, entry := range entries {
		taken[strings.ToLower(entry.Name())] = true
	}
	if agent != "" {
		sources, err := openRepositorySources(r.repo)
		if err != nil {
			without(all, err)
			return nil
		}
		defer sources.Close()
		// co:op's own setup links this folder to the repository's shared one.
		folder, err := sources.resolveSource(filepath.Join(agents.ProjectDir(agent), "skills"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			without(all, err)
			return nil
		}
		for name := range r.files {
			if err != nil {
				break // the repository has no skills for this agent
			}
			// One that cannot be looked at counts as there: the repository's own skill must win.
			some, err := sources.exists(filepath.Join(folder, name), true)
			taken[strings.ToLower(name)] = taken[strings.ToLower(name)] || some || err != nil
		}
	}
	var added []string
	for _, name := range slices.Sorted(maps.Keys(r.files)) {
		if taken[strings.ToLower(name)] {
			continue
		}
		files := map[string]personalFile{}
		for inside, file := range r.files[name] {
			files[filepath.FromSlash(inside)] = personalFile(file)
		}
		if err := seedPersonalFiles(filepath.Join(dir, name), files); err != nil {
			without(name, errors.Join(err, os.RemoveAll(filepath.Join(dir, name))))
			continue
		}
		taken[strings.ToLower(name)] = true
		added = append(added, name)
	}
	return added
}

// removeSkillCopy deletes a library skill's copy after the run. An agent can leave folders in it that
// their owner cannot write to; no link is followed.
func removeSkillCopy(dir string) error {
	if os.RemoveAll(dir) == nil {
		return nil
	}
	_ = filepath.WalkDir(dir, func(at string, entry os.DirEntry, _ error) error {
		if entry != nil && entry.IsDir() {
			_ = os.Chmod(at, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}
