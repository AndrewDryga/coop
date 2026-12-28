package scaffold

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/safefile"
	"github.com/AndrewDryga/coop/internal/shadowpath"
	"github.com/AndrewDryga/coop/internal/taskstate"
	"go.yaml.in/yaml/v3"
)

// InitSubproject scaffolds the MINIMAL coop set for a monorepo member: just its own task queue.
// Members share the root's AGENTS.md, skills, rules, hooks, box — AND its single top-level
// .agent/project.yaml (members never get their own) — so they're pure task-queue holders. Each member
// still has its OWN tasks (per-component work) and backlog (the xx_backlog drawer, created on demand by
// `coop backlog add`); the root keeps a queue too, for changes that span members. Writes only what's absent.
// repo is the monorepo root, which bounds every write, and dir the member. It reports nothing:
// the caller names the members it set up.
func InitSubproject(repo, dir string) error {
	_, err := (&scaffolder{repo: repo}).initQueueFolder(filepath.Join(dir, ".agent", "tasks"))
	return err
}

// QueueSetup is what InitQueue wrote, so the command that set the queue up can say so.
type QueueSetup struct {
	Readme    bool // the queue's README.md: how tasks work, and the template new tasks start from
	Gitignore bool // .gitignore gained the lines that keep task folders out of Git
}

// InitQueue is the queue part of Init, for the `coop tasks add` or `coop backlog add` that starts a
// queue: queue's state folders and README.md, and the .gitignore lines that keep its task folders
// out of Git, coop's stanza for .agent/tasks and lines of its own for any other folder. queue is
// the queue folder inside repo. A .gitignore coop cannot edit stops it before anything is written,
// and nothing that exists is replaced.
func InitQueue(repo, queue string) (QueueSetup, error) {
	if err := CheckGitignore(repo); err != nil {
		return QueueSetup{}, err
	}
	rel, err := filepath.Rel(repo, queue)
	if err != nil || !filepath.IsLocal(rel) {
		return QueueSetup{}, fmt.Errorf("the task queue %s is not inside %s", queue, repo)
	}
	s := &scaffolder{repo: repo}
	ignored, err := s.updateGitignore(nil, filepath.ToSlash(rel), writeAndSync)
	if err != nil {
		return QueueSetup{}, err
	}
	readme, err := s.initQueueFolder(queue)
	return QueueSetup{Readme: readme, Gitignore: ignored}, err
}

// initQueueFolder makes the state folders of queue and its README.md when it has none, reporting
// whether it wrote the README.
func (s *scaffolder) initQueueFolder(queue string) (bool, error) {
	dirs := make([]string, 0, len(taskstate.All))
	for _, st := range taskstate.All {
		dirs = append(dirs, filepath.Join(queue, st))
	}
	if err := mkdirs(s.repo, dirs...); err != nil {
		return false, err
	}
	readme, err := templates.ReadFile("templates/agent/tasks/README.md")
	if err != nil {
		return false, err
	}
	return writeNewRepoFile(s.repo, filepath.Join(queue, "README.md"), readme, 0o644, writeAndSync)
}

// DetectSubprojects returns the directories under repo that are themselves coop projects (they
// contain a .agent/ dir) — a monorepo's members. Paths are repo-relative and slash-separated
// ("terraform/environments/va1"), sorted; empty for a single project.
//
// The walk goes to ANY depth, because a member is not always a direct child: an infra repo nests
// its terraform roots (terraform/environments/va1), and requiring depth-1 meant those layouts had
// to hand-edit .agent/project.yaml forever. A member can also sit INSIDE another member — the same
// repo keeps terraform/environments/va1/blitz-apps as its own root with its own queue — so the walk
// descends into a member too. That is safe because each member's queue is its own directory
// (<member>/.agent/tasks): a nested member's tasks are never also its parent's, and the only place
// nesting matters is which queue a path belongs to, where the nearest member wins. Two prunes keep
// the walk cheap:
//   - hidden dirs (.git, .agent, .terraform, …) — never members, and the heavy ones live there
//   - the build/vendor dirs in subprojectSkipDirs, which can hold thousands of files
//
// A box can swap any folder it can write for a FIFO or a link while the walk runs. Each folder is
// opened from the one above it without following a link or waiting on a FIFO, so the walk stays in
// the repository's real folders, a member's .agent must be a real folder too, and a folder that is
// no longer one when opened stops the walk at once with an error naming it. A folder coop cannot
// open or list for another reason is skipped: it holds no member coop could use. The repository
// folder itself must be a real folder too, opened without waiting.
func DetectSubprojects(repo string) ([]string, error) {
	folders, err := SurveyFolders(repo)
	return folders.Subprojects, err
}

// Folders is what one walk of a repository finds below its root: walking a large one again for each
// question would double the wait. Paths are repo-relative, slash-separated and sorted.
type Folders struct {
	Subprojects []string // see DetectSubprojects
	// ToolVersions are the .tool-versions files below the root.
	ToolVersions []string
	// Manifests are the files below the root that imply a language with a build folder (buildFolders).
	Manifests []string
	// NodeVersions are the .nvmrc and .node-version files below the root.
	NodeVersions []string
}

// SurveyFolders is the walk DetectSubprojects describes.
func SurveyFolders(repo string) (Folders, error) {
	root, err := safefile.OpenRoot(repo)
	if err != nil {
		return Folders{}, err
	}
	defer root.Close()
	var found Folders
	var walk func(dir *os.File, rel string) error
	walk = func(dir *os.File, rel string) error {
		entries, err := dir.ReadDir(-1)
		if err != nil {
			return nil
		}
		afterListed(rel)
		for _, e := range entries {
			if rel != "" && e.Type().IsRegular() {
				switch e.Name() {
				case ".tool-versions":
					found.ToolVersions = append(found.ToolVersions, path.Join(rel, e.Name()))
				case ".nvmrc", ".node-version":
					found.NodeVersions = append(found.NodeVersions, path.Join(rel, e.Name()))
				}
				if marksBuildFolder(e.Name()) {
					found.Manifests = append(found.Manifests, path.Join(rel, e.Name()))
				}
			}
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || subprojectSkipDirs[e.Name()] {
				continue
			}
			childRel := path.Join(rel, e.Name())
			if len(childRel) >= maxWalkPath {
				continue // a box can nest folders without end; nothing can name a member this deep
			}
			child, err := safefile.OpenDir(dir, e.Name())
			if errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
				return fmt.Errorf("the folder %s changed while co:op was opening it", childRel)
			} else if err != nil {
				continue
			}
			if mode, err := safefile.LstatMode(child, ".agent"); err == nil && mode.IsDir() {
				found.Subprojects = append(found.Subprojects, childRel) // a member — and it may hold members of its own
			}
			err = walk(child, childRel)
			_ = child.Close()
			if err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(root, ""); err != nil {
		return Folders{}, err
	}
	sort.Strings(found.Subprojects)
	sort.Strings(found.ToolVersions)
	sort.Strings(found.Manifests)
	sort.Strings(found.NodeVersions)
	return found, nil
}

// maxWalkPath bounds how deep the subproject walk goes, by a folder's path inside the repository.
// Opening each folder from its parent has no path limit of its own, so a box could make the walk
// hold a folder open and a longer path in memory for every level of a chain it nests without end.
// 1024 bytes is macOS's PATH_MAX: no later command could open a member deeper than that anyway.
const maxWalkPath = 1024

// Injectable only in tests that swap a folder after the subproject walk or Docker detection listed
// the folder holding it.
var afterListed = func(dirRel string) {}

// subprojectSkipDirs are directories the member walk never descends into: dependency and build
// output that can hold tens of thousands of files and never holds a coop project.
var subprojectSkipDirs = map[string]bool{
	"node_modules": true, "vendor": true, "deps": true, "_build": true, "target": true,
	"build": true, "dist": true, "tmp": true, "coverage": true, "__pycache__": true,
}

// WriteProject writes <dir>/.agent/project.yaml if it's absent, reporting whether it wrote one. A
// non-empty subprojects list makes it a monorepo root listing them; selected catalog services add
// the filtered service rules the generated Compose file needs, and box.private lists the build folders
// the project's languages need private and Git tracks nothing in. It never clobbers an existing file
// (so re-running init keeps your edits — cmdInit notes any newly-detected members instead).
func WriteProject(dir string, subprojects []string, services ...string) (bool, error) {
	entries, err := subprojectEntries(subprojects)
	if err != nil {
		return false, err
	}
	private, _, err := neededPrivateFolders(dir)
	if err != nil {
		return false, err
	}
	dest := filepath.Join(dir, project.File)
	return writeNewRepoFile(dir, dest, []byte(projectYAML(entries, private, services...)), 0o644, writeAndSync)
}

// subprojectEntries are the subprojects list's items for names, each written so YAML reads back
// exactly the folder's name: plain where YAML reads it so, else double-quoted. A box can name a
// member folder, and one name YAML misreads, or cannot read, breaks project.yaml for every command.
// A name that does not read back even quoted, such as one that is not UTF-8, is refused.
func subprojectEntries(names []string) ([]string, error) {
	entries := make([]string, 0, len(names))
	for _, name := range names {
		entry := ""
		for _, scalar := range []string{name, strconv.Quote(name)} {
			var got []string
			if !strings.ContainsAny(scalar, "\r\n") && yaml.Unmarshal([]byte("- "+scalar+"\n"), &got) == nil && len(got) == 1 && got[0] == name {
				entry = "  - " + scalar
				break
			}
		}
		if entry == "" {
			return nil, fmt.Errorf("the subproject folder name %q cannot be written to %s so that it reads back the same; rename the folder", name, project.File)
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// RegisterSubprojects adds any detected member missing from an EXISTING project.yaml's
// subprojects: list, returning what it added. A repo grows members after its first init, and
// leaving them unlisted means coop silently ignores their queues.
//
// The edit is surgical text, not a YAML re-marshal: project.yaml is a commented template that
// documents every key, and round-tripping it through a YAML encoder would strip all of that.
// Missing file, a subprojects: block coop can't confidently locate, or an edit that would not read
// back as the old members plus the new → returns nothing and changes nothing, so the caller's
// advisory stays the fallback.
func RegisterSubprojects(repo string, detected []string) ([]string, error) {
	return registerSubprojects(repo, detected, writeAndSync)
}

func registerSubprojects(repo string, detected []string, write scaffoldFileWrite) ([]string, error) {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return nil, fmt.Errorf("open scaffold root %s: %w", repo, err)
	}
	defer root.Close()
	before, present, err := readProjectFile(root, project.File, project.File)
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, nil // no project.yaml — WriteProject creates one with the members already in it
	}
	defer before.dir.Close()
	pj, err := project.Parse(before.data)
	if err != nil {
		return nil, err // malformed: don't compound it by editing
	}
	var missing []string
	for _, s := range detected {
		if !slices.Contains(pj.Subprojects, s) {
			missing = append(missing, s)
		}
	}
	if len(missing) == 0 {
		return nil, nil
	}

	lines := strings.Split(strings.TrimSuffix(string(before.data), "\n"), "\n")
	entries, err := subprojectEntries(missing)
	if err != nil {
		return nil, err
	}

	// Case 1: a real `subprojects:` block — append after its last item, keeping the list sorted.
	if at := indexOfLine(lines, "subprojects:"); at >= 0 {
		// New items take the list's own indent ("- api", "    - api"), read off its first item.
		prefix := "  - "
		if at+1 < len(lines) {
			if item := strings.TrimLeft(lines[at+1], " "); strings.HasPrefix(item, "- ") {
				prefix = lines[at+1][:len(lines[at+1])-len(item)] + "- "
			}
		}
		for i, entry := range entries {
			entries[i] = prefix + strings.TrimPrefix(entry, "  - ")
		}
		end := at + 1
		for end < len(lines) && strings.HasPrefix(lines[end], prefix) {
			end++
		}
		merged := append(append([]string{}, lines[at+1:end]...), entries...)
		sort.Strings(merged)
		lines = append(lines[:at+1], append(merged, lines[end:]...)...)
	} else if at := indexOfLine(lines, "# subprojects: [api, web]"); at >= 0 {
		// Case 2: the untouched placeholder from the scaffold — replace it with a real block.
		block := append([]string{"subprojects:"}, entries...)
		sort.Strings(block[1:])
		lines = append(lines[:at], append(block, lines[at+1:]...)...)
	} else {
		return nil, nil // hand-restructured file — leave it alone and let the caller advise
	}
	next := []byte(strings.Join(lines, "\n") + "\n")
	// A text edit is a guess about the file's layout. Write it only when the result reads back as
	// exactly the old members plus the missing ones; anything else would corrupt project.yaml for
	// every command, so leave the file alone and let the caller advise.
	after, err := project.Parse(next)
	if err != nil || !slices.Equal(slices.Sorted(slices.Values(after.Subprojects)),
		slices.Sorted(slices.Values(append(slices.Clone(pj.Subprojects), missing...)))) {
		return nil, nil
	}
	if err := replaceProjectFile(before, project.File, next, write); err != nil {
		return nil, err
	}
	return missing, nil
}

// ServiceRule is the network rule a filtered box needs to reach one service: TCP to the Compose
// service by name, on the ports it listens on.
type ServiceRule struct {
	Service string // the Compose service name, "db"
	Ports   []int  // the ports the service listens on, [5432]
}

// ServiceRules is what AddServiceRules did to project.yaml's network requests.
type ServiceRules struct {
	Added    []ServiceRule // rules written into box.egress_rules
	Unplaced []ServiceRule // rules the project still needs that coop could not place safely
}

// AddServiceRules asks for the network rule each named catalog service needs, in a project.yaml
// that selects filtered networking and does not ask for that service yet. A filtered box never
// joins the shared services network, so a service with no rule is one every launch refuses on
// until somebody writes the rule by hand. The rules stay requests until `coop approve`.
//
// Like RegisterSubprojects, the edit is surgical text: project.yaml is a commented template, and a
// YAML round trip would strip every comment. The rules join an existing box.egress_rules list,
// replace the template's untouched commented example, or start a list in a file with neither. Any
// other layout is the person's, and the result must read back with exactly the new rules added;
// otherwise nothing is written and the rules come back as Unplaced for the caller to show.
func AddServiceRules(repo string, services []string) (ServiceRules, error) {
	return addServiceRules(repo, services, writeAndSync)
}

func addServiceRules(repo string, services []string, write scaffoldFileWrite) (ServiceRules, error) {
	return editServiceRules(repo, write, func(pj *project.Project) []ServiceRule {
		// An open box joins the services' network and an offline one reaches nothing, and project.yaml
		// refuses rules outside filtered mode, so only a filtered project asks for them.
		if pj.Box.Egress != "filtered" {
			return nil
		}
		return catalogRules(services)
	})
}

// AddApprovedServiceRules adds rules a person just said yes to, for services of any name, in a
// project filtered by default as well as one that says so. Mode is not checked here: only a filtered
// box is refused for lacking rules, and project.yaml refuses them where the file says otherwise, so
// those come back Unplaced. A project with no file gets the template a fresh init writes.
func AddApprovedServiceRules(repo string, rules []ServiceRule) (ServiceRules, error) {
	if _, err := WriteProject(repo, nil); err != nil {
		return ServiceRules{}, err
	}
	return editServiceRules(repo, writeAndSync, func(*project.Project) []ServiceRule { return rules })
}

// editServiceRules is the one edit behind both: the rules wanted join the file, less the services
// it already asks for.
func editServiceRules(repo string, write scaffoldFileWrite, wanted func(*project.Project) []ServiceRule) (ServiceRules, error) {
	var out ServiceRules
	root, err := os.OpenRoot(repo)
	if err != nil {
		return out, fmt.Errorf("open scaffold root %s: %w", repo, err)
	}
	defer root.Close()
	before, present, err := readProjectFile(root, project.File, project.File)
	if err != nil || !present {
		return out, err
	}
	defer before.dir.Close()
	pj, err := project.Parse(before.data)
	if err != nil {
		return out, err
	}
	var missing []ServiceRule
	for _, rule := range wanted(pj) {
		if !requestsService(pj, rule.Service) { // a rule the person already wrote is theirs, port and all
			missing = append(missing, rule)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	lines := strings.Split(strings.TrimSuffix(string(before.data), "\n"), "\n")
	next, placed := spliceServiceRules(lines, missing)
	if !placed {
		out.Unplaced = missing
		return out, nil
	}
	data := []byte(strings.Join(next, "\n") + "\n")
	after, err := project.Parse(data)
	if err != nil || len(after.Box.EgressRules) != len(pj.Box.EgressRules)+len(missing) {
		out.Unplaced = missing
		return out, nil
	}
	for _, rule := range missing {
		if !requestsService(after, rule.Service) {
			out.Unplaced = missing
			return out, nil
		}
	}
	if err := replaceProjectFile(before, project.File, data, write); err != nil {
		return ServiceRules{}, err
	}
	out.Added = missing
	return out, nil
}

// requestsService reports whether the project already asks for a Compose service by name.
func requestsService(pj *project.Project, service string) bool {
	for _, rule := range pj.Box.EgressRules {
		if rule.To.Service == service {
			return true
		}
	}
	return false
}

// spliceServiceRules adds the rules to a real `  egress_rules:` list, after its last item and in
// that list's own indentation, or turns the template's untouched commented example into a list. A
// file that mentions no list starts one under its `box:`, or in a new `box:` at the end when it has
// none. An edited example is the person's draft, and the caller's read-back catches what else this
// cannot place, such as a flow-style box.
func spliceServiceRules(lines []string, rules []ServiceRule) ([]string, bool) {
	if at := indexOfLine(lines, "  egress_rules:"); at >= 0 {
		end, indent, seen := at+1, "    ", false
		for i := at + 1; i < len(lines); i++ {
			trimmed := strings.TrimSpace(lines[i])
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue // a trailing comment may introduce the next key; the last item decides the end
			}
			lead := lines[i][:len(lines[i])-len(strings.TrimLeft(lines[i], " "))]
			if len(lead) < 2 || len(lead) == 2 && !strings.HasPrefix(trimmed, "- ") {
				break // the next key under box:, or a top-level one
			}
			if !seen && strings.HasPrefix(trimmed, "- ") {
				indent, seen = lead, true
			}
			end = i + 1
		}
		return slices.Concat(lines[:end], serviceRuleLines(indent, rules), lines[end:]), true
	}
	list := append([]string{"  egress_rules:"}, serviceRuleLines("    ", rules)...)
	at := indexOfLine(lines, "  # egress_rules:")
	if at < 0 {
		if box := indexOfLine(lines, "box:"); box >= 0 {
			return slices.Concat(lines[:box+1], list, lines[box+1:]), true
		}
		return slices.Concat(lines, []string{"", "box:"}, list), true
	}
	if at+len(egressRulesExample) >= len(lines) || !slices.Equal(lines[at+1:at+1+len(egressRulesExample)], egressRulesExample) {
		return nil, false
	}
	return slices.Concat(lines[:at], list, lines[at+1+len(egressRulesExample):]), true
}

// egressRulesExample is the commented example the template writes under `# egress_rules:` when no
// service asks for a rule; AddServiceRules replaces it, untouched, with the real list.
var egressRulesExample = []string{
	`  #   - to: {domain: "docs.example.com"}`,
	"  #     protocol: tls",
	"  #     ports: [443]",
}

// catalogRules are the rules the named catalog services need, in catalog order.
func catalogRules(services []string) []ServiceRule {
	var rules []ServiceRule
	for _, name := range ComposeServices {
		if slices.Contains(services, name) {
			unit := composeCatalog[name]
			rules = append(rules, ServiceRule{Service: unit.service, Ports: slices.Clone(unit.ports)})
		}
	}
	return rules
}

// serviceRuleLines renders rules as egress_rules list items at indent, the way the template does.
func serviceRuleLines(indent string, rules []ServiceRule) []string {
	var lines []string
	for _, rule := range rules {
		ports := make([]string, 0, len(rule.Ports))
		for _, port := range rule.Ports {
			ports = append(ports, strconv.Itoa(port))
		}
		lines = append(lines,
			fmt.Sprintf("%s- to: {service: %q}", indent, rule.Service),
			indent+"  protocol: tcp",
			fmt.Sprintf("%s  ports: [%s]", indent, strings.Join(ports, ", ")))
	}
	return lines
}

// projectFileSnapshot is a repository file read for an in-place edit, with the handle of the
// directory it came from; the caller closes dir. Staging and renaming through that same handle
// keeps the edit where the content was read, even if a box swaps a parent directory for a link in
// between — otherwise a file hidden from the box could be read and then written where it can look.
// Only readProjectFile makes one, and it refuses a file hidden from the box, so the temporary file
// stageProjectFile writes beside the original never lands beside a hidden one.
type projectFileSnapshot struct {
	dir  *os.Root
	name string
	info os.FileInfo
	data []byte
}

func readProjectFile(root *os.Root, rel, display string) (snap projectFileSnapshot, present bool, err error) {
	dir, name, err := openVisibleDir(root, rel, display)
	if errors.Is(err, os.ErrNotExist) {
		return snap, false, nil
	} else if err != nil {
		return snap, false, err
	}
	defer func() {
		if !present {
			_ = dir.Close()
		}
	}()
	file, info, err := openRegular(dir, name, display)
	if errors.Is(err, os.ErrNotExist) {
		return snap, false, nil
	} else if err != nil {
		return snap, false, err
	}
	defer file.Close()
	// A box can leave a sparse file of any size where the file belongs; reading it whole would
	// exhaust the host's memory, so the edit stops past 1 MiB.
	data, err := io.ReadAll(io.LimitReader(file, maxReadBytes+1))
	if err != nil {
		return snap, false, fmt.Errorf("read %s: %w", display, pathCause(err))
	}
	if len(data) > maxReadBytes {
		return snap, false, tooLarge{display}
	}
	return projectFileSnapshot{dir: dir, name: name, info: info, data: data}, true, nil
}

// openRegular opens the file rel inside dir for reading, and refuses anything there but a regular
// file, a link included, as "<display> must be a regular file". A box can leave a FIFO or a device
// where the file belongs, so the open never waits for a writer. A missing file matches
// os.ErrNotExist.
func openRegular(dir *os.Root, rel, display string) (*os.File, os.FileInfo, error) {
	file, err := dir.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if info, statErr := dir.Lstat(rel); errors.Is(statErr, os.ErrNotExist) {
			return nil, nil, statErr
		} else if statErr == nil && !info.Mode().IsRegular() {
			return nil, nil, notRegular{display}
		}
		return nil, nil, fmt.Errorf("open %s: %w", display, pathCause(err))
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, fmt.Errorf("inspect %s: %w", display, pathCause(err))
	}
	// os.Root follows a link that stays inside it, even with O_NOFOLLOW, so only comparing the
	// opened file with the named entry refuses a link at the file itself.
	if named, err := dir.Lstat(rel); err != nil || !info.Mode().IsRegular() || !os.SameFile(info, named) {
		_ = file.Close()
		return nil, nil, notRegular{display}
	}
	return file, info, nil
}

// pathCause is the reason inside a path error, for a message that already names the file and the
// step: "open .tool-versions: permission denied", not "...: openat .tool-versions: permission denied".
func pathCause(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}

// maxReadBytes bounds a project file coop only reads. A box can leave a sparse file of any size
// where one belongs, and reading it whole would exhaust the host's memory.
const maxReadBytes = 1 << 20

// readRegular reads the regular file rel inside dir, for a caller that only reads it. Unlike an
// edit, it follows a link that stays inside dir, as os.Root does, so a project may keep its
// .tool-versions or Compose file as a link; os.Root refuses one that leads out. The open never waits
// on a FIFO, and anything that is not a regular file, or is larger than 1 MiB, is refused with a
// message naming display. A missing file matches os.ErrNotExist.
func readRegular(dir *os.Root, rel, display string) ([]byte, error) {
	data, err := safefile.ReadRegularIn(dir, rel, maxReadBytes)
	var failure *safefile.ReadFailure
	switch {
	case err == nil:
		return data, nil
	case errors.Is(err, safefile.ErrNotRegular):
		return nil, notRegular{display}
	case errors.Is(err, safefile.ErrTooLarge):
		return nil, tooLarge{display}
	case errors.As(err, &failure):
		return nil, fmt.Errorf("%s %s: %w", failure.Stage, display, pathCause(failure.Err))
	case errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	// The open failed.
	if info, statErr := dir.Lstat(rel); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, linkOut{display} // os.Root refuses a link that leads out of dir
	} else if statErr == nil && !info.Mode().IsRegular() {
		return nil, notRegular{display}
	}
	return nil, fmt.Errorf("open %s: %w", display, pathCause(err))
}

// tooLarge refuses a project file over 1 MiB. It answers errors.Is(err, ErrNotRegular), so coop
// init gives the remedy it gives any file in the way: fix the file, not its permissions.
type tooLarge struct{ file string }

func (e tooLarge) Error() string        { return e.file + " is larger than 1 MiB" }
func (e tooLarge) Is(target error) bool { return target == ErrNotRegular }

// linkOut refuses a link that leads out of the project where coop only reads a file. It answers
// errors.Is(err, ErrNotRegular) like notRegular, with a sentence that names the real problem.
type linkOut struct{ file string }

func (e linkOut) Error() string        { return e.file + " is a link to a file outside the project" }
func (e linkOut) Is(target error) bool { return target == ErrNotRegular }

// notRegular refuses a link or special file where coop reads or edits a regular file. It keeps its
// own sentence while answering errors.Is(err, ErrNotRegular), so coop init gives the remedy it gives
// any entry in the way: fix the path, not its permissions.
type notRegular struct{ file string }

func (e notRegular) Error() string        { return e.file + " must be a regular file" }
func (e notRegular) Is(target error) bool { return target == ErrNotRegular }

// HiddenFile is an in-place edit refused because the box cannot see the file. LeadsTo is the hidden
// path the given one reaches through a link or another spelling, or empty. Exported because the
// remedy differs: stop hiding the file or fix the path, not fix permissions.
type HiddenFile struct{ File, LeadsTo string }

func (e HiddenFile) Error() string {
	if e.LeadsTo != "" {
		return "co:op will not edit " + e.File + " because it leads to " + e.LeadsTo + ", which is hidden from the box"
	}
	return "co:op will not edit " + e.File + " because it is hidden from the box"
}

// Injectable only in tests that swap a held directory before its .coopignore is read.
var afterDirHeld = func(dirRel string) {}

// openVisibleDir opens the directory holding rel for an in-place edit, refusing a file the box
// cannot see. The edit writes a temporary copy beside the file and renames it over the original,
// and the box can read both when it can read the directory. A box can write box.compose, so without
// this check it could point coop init at a file hidden from it, such as config/database.yml, and
// read the copy.
//
// The box hides a file by the path its mounts walk: through real directories (ComputeMounts never
// follows a link), under the names the volume stores. Links in rel's directory are resolved first,
// and a case-insensitive volume, the default on a Mac, finds config/prod.yml as CONFIG/prod.yml, so
// the directory is then opened one real directory at a time, and the stored names found on the way
// are judged against the .coopignore rules read through those same open directories. Each directory
// opened must be the one Lstat found there, which stops a box that swaps in a link to another
// directory after the links were resolved, and reading the rules through the open directories stops
// one that swaps a directory after it was opened. A .coopignore coop cannot read stops the edit,
// since coop cannot tell what it hides. A file whose directory does not exist yet is not judged:
// creating it copies nothing from the repository. The returned name is the file's stored name, or
// rel's when the file does not exist.
func openVisibleDir(root *os.Root, rel, display string) (*os.Root, string, error) {
	repo, err := filepath.EvalSymlinks(root.Name())
	if err != nil {
		return nil, "", fmt.Errorf("open %s: %w", display, err)
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(repo, filepath.Dir(rel)))
	if err != nil {
		return nil, "", fmt.Errorf("open %s: %w", display, err)
	}
	realDir, err := filepath.Rel(repo, resolved)
	if err != nil || !filepath.IsLocal(realDir) {
		return nil, "", fmt.Errorf("open %s: its folder is outside the repository", display)
	}
	dir, err := root.OpenRoot(".")
	if err != nil {
		return nil, "", fmt.Errorf("open %s: %w", display, err)
	}
	policy, err := heldPolicy(nil, "", dir, repo)
	if err != nil {
		_ = dir.Close()
		return nil, "", fmt.Errorf("read the .coopignore rules for %s: %w", display, err)
	}
	var stored []string
	if realDir != "." {
		for _, name := range strings.Split(realDir, string(filepath.Separator)) {
			next, storedDir, err := openRealDir(dir, name)
			_ = dir.Close()
			if err != nil {
				return nil, "", fmt.Errorf("open %s: %w", display, err)
			}
			dir, stored = next, append(stored, storedDir)
			dirRel := path.Join(stored...)
			afterDirHeld(dirRel)
			if policy, err = heldPolicy(policy, dirRel, dir, repo); err != nil {
				_ = dir.Close()
				return nil, "", fmt.Errorf("read the .coopignore rules for %s: %w", display, err)
			}
		}
	}
	name, _, err := storedName(dir, filepath.Base(rel))
	if errors.Is(err, os.ErrNotExist) {
		name = filepath.Base(rel)
	} else if err != nil {
		_ = dir.Close()
		return nil, "", fmt.Errorf("open %s: %w", display, err)
	}
	if realFile := path.Join(append(stored, name)...); policy.Shadowed(realFile) {
		_ = dir.Close()
		refusal := HiddenFile{File: display}
		if realFile != filepath.ToSlash(rel) {
			refusal.LeadsTo = realFile
		}
		return nil, "", refusal
	}
	return dir, name, nil
}

// heldPolicy adds the .coopignore of a directory this edit holds open, read through that same
// handle. Rules read by path could come from a directory a box swapped in after this one was opened,
// pairing the bytes of one directory with the rules of another. A nil policy starts at the root,
// and carries the rules of the folders above repo, the way the box's mounts do.
func heldPolicy(policy *shadowpath.Snapshot, dirRel string, dir *os.Root, repo string) (*shadowpath.Snapshot, error) {
	held, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer held.Close()
	var next *shadowpath.Snapshot
	if policy != nil {
		next, err = policy.Extend(dirRel, held)
	} else {
		var tree *os.File
		if tree, next, err = shadowpath.OpenTree(held, repo, ""); err == nil {
			_ = tree.Close()
		}
	}
	if err != nil {
		return nil, err // a .coopignore coop cannot read is a shadowpath.UnreadableCoopignore naming it
	}
	return next, nil
}

// openRealDir opens the real directory Lstat finds at name inside dir and returns the name dir
// stores for it. The open goes through openDir, so a FIFO a box swaps in after the Lstat fails at
// once instead of freezing coop init. os.Root follows a link that stays inside the repository, so a
// link a box swaps in after the Lstat is opened too; the directory opened must then be the one Lstat
// found, which refuses a link to any other directory. A link back to that same directory gets
// through, and the edit still reads the rules and the file from the directory Lstat found. The
// caller resolved the links on the way, so a link Lstat finds was swapped in since; anything else
// that is not a directory, such as a FIFO, is simply not a folder.
func openRealDir(dir *os.Root, name string) (*os.Root, string, error) {
	stored, named, err := storedName(dir, name)
	if err != nil {
		return nil, "", err
	}
	switch {
	case named.IsDir():
		child, err := openDir(dir, stored)
		if err != nil {
			return nil, "", err
		}
		if opened, err := child.Stat("."); err == nil && os.SameFile(named, opened) {
			return child, stored, nil
		}
		_ = child.Close()
	case named.Mode()&os.ModeSymlink == 0:
		return nil, "", fmt.Errorf("%s is not a folder", name)
	}
	return nil, "", fmt.Errorf("%s changed while co:op was opening it", name)
}

// storedName returns the name dir stores for the entry name finds, and that entry's Lstat. They
// differ only on a volume that finds one name by another spelling, so the listing is searched only
// then, by identity, which also matches a different Unicode normalization.
func storedName(dir *os.Root, name string) (string, os.FileInfo, error) {
	named, err := dir.Lstat(name)
	if err != nil {
		return "", nil, err
	}
	listing, err := dir.Open(".")
	if err != nil {
		return "", nil, err
	}
	defer listing.Close()
	names, err := listing.Readdirnames(-1)
	if err != nil {
		return "", nil, err
	}
	if slices.Contains(names, name) {
		return name, named, nil
	}
	for _, stored := range names {
		if info, err := dir.Lstat(stored); err == nil && os.SameFile(info, named) {
			return stored, named, nil
		}
	}
	return "", nil, fmt.Errorf("%s changed while co:op was opening it", name)
}

// replaceProjectFile writes next beside the file it read and renames it into place, so a failed
// write leaves the original untouched.
func replaceProjectFile(before projectFileSnapshot, display string, next []byte, write scaffoldFileWrite) error {
	tmp, err := stageProjectFile(before, display, next, write)
	if err != nil {
		return err
	}
	defer before.dir.Remove(tmp)
	if err := before.dir.Rename(tmp, before.name); err != nil {
		return fmt.Errorf("replace %s: %w", display, err)
	}
	return nil
}

func stageProjectFile(before projectFileSnapshot, display string, data []byte, write scaffoldFileWrite) (string, error) {
	perm := before.info.Mode().Perm()
	for attempt := 0; attempt < 100; attempt++ {
		name := fmt.Sprintf(".%s.coop-%d-%d.tmp", before.name, os.Getpid(), attempt)
		shown := filepath.Join(filepath.Dir(display), name) // the copy's path, for repoPath
		file, err := before.dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("create temporary %s: %w", display, repoPath(err, shown))
		}
		// Creation applies umask; replacement must retain the original file's permissions.
		if err := file.Chmod(perm); err != nil {
			_ = file.Close()
			_ = before.dir.Remove(name)
			return "", fmt.Errorf("preserve permissions for %s: %w", display, repoPath(err, shown))
		}
		if err := write(file, data); err != nil {
			_ = file.Close()
			_ = before.dir.Remove(name)
			return "", fmt.Errorf("write temporary %s: %w", display, repoPath(err, shown))
		}
		if err := file.Close(); err != nil {
			_ = before.dir.Remove(name)
			return "", fmt.Errorf("close temporary %s: %w", display, repoPath(err, shown))
		}
		return name, nil
	}
	return "", fmt.Errorf("create temporary %s: too many stale temporary files", display)
}

func indexOfLine(lines []string, want string) int {
	for i, l := range lines {
		if strings.TrimRight(l, " \t") == want {
			return i
		}
	}
	return -1
}

// projectYAML is the new-file template: the project's settings, commented out at their default,
// so the file itself is the reference (review:, which only a review check reads, is left to
// docs/configuration.md). The prose stays short because `coop help init`
// and the command pages carry the explanation — a config comment that repeats a help page goes
// stale on its own schedule. A re-init never rewrites an existing file.
func projectYAML(subprojectEntries, private []string, services ...string) string {
	var b strings.Builder
	b.WriteString("# co:op project settings. Commit this file with your project.\n")
	b.WriteString("# Help: coop help init\n\n")
	if len(subprojectEntries) > 0 {
		b.WriteString("# Include each subproject's task queue.\n")
		b.WriteString("subprojects:\n")
		for _, entry := range subprojectEntries {
			b.WriteString(entry + "\n")
		}
	} else {
		b.WriteString("# Include task queues from subprojects that have their own .agent/ folder.\n")
		b.WriteString("# subprojects: [api, web]\n")
	}
	b.WriteString(`
# Open a server running in the box from your host browser.
# The server must listen on 0.0.0.0. co:op prints the host URL when the box starts.
# serve:
#   ports: [5173]

box:
  # filtered: allow the agent's provider and destinations you approve.
  # offline: block network access.
  # open: allow unrestricted network access.
  # Review changes with coop approve before starting a new run.
  egress: filtered

  # Network rules new runs use once you approve them.
`)
	list := []string{"  # egress_rules:"}
	list = append(list, egressRulesExample...)
	if rules := catalogRules(services); len(rules) > 0 {
		list = append([]string{"  egress_rules:"}, serviceRuleLines("    ", rules)...)
	}
	b.WriteString(strings.Join(list, "\n") + "\n")
	b.WriteString(`
  # Use a project Dockerfile or Compose file instead of the default paths.
  # dockerfile: .agent/Dockerfile
  # compose: .agent/compose.yml

  # Non-secret environment values for the box. COOP_ names are reserved.
  # Values in your host agents/env file take priority.
  # env:
  #   PGHOST: db
  #   PGPORT: "5432"

  # Folders each box keeps in a volume of this checkout's own, so the box's Linux
  # packages and build output never mix with yours.
`)
	if len(private) > 0 {
		b.WriteString("  private: [" + strings.Join(private, ", ") + "]\n")
	} else {
		b.WriteString("  # private: [node_modules]\n")
	}
	b.WriteString(`
  # Start project services automatically (default: true).
  # auto_up: false

  # Join the project services' network (default: true). Filtered boxes never
  # join it: they reach a service only through its rule in egress_rules.
  # network: false

  # Memory and CPU limits for each box.
  # memory: 4g
  # cpus: "4"

  # Maximum processes (default: 4096). This file can only lower it; set COOP_PIDS to raise it.
  # pids: 2048

# Add instructions when work touches matching paths.
# Shared AGENTS.md/CLAUDE.md instructions are included automatically.
# context:
#   routes:
#     - paths: [billing/**, "**/*.sql"]
#       include: [.agent/kb/billing.md]

# Checks to run in the box before coop fork merge accepts the changes. If a wrapper or source file
# implements that command, list each exact path so loop review treats edits as protected changes.
# Built-in Makefiles, CI, hooks and co:op config remain protected automatically; this list adds only
# the project-specific files co:op cannot infer safely.
# gate: <this project's check command>
# gate_sources: [run, tools/internal/devtool/gates.go]
`)
	return b.String()
}
