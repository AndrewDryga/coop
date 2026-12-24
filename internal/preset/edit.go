package preset

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/safefile"
	"github.com/AndrewDryga/coop/internal/shadowpath"
	"go.yaml.in/yaml/v3"
	"golang.org/x/sys/unix"
)

var (
	// ErrChanged says a preset's files are not the ones the edit was made on.
	ErrChanged = errors.New("the preset's files changed since they were read")
	// ErrLayout says preset.yaml is written in a form this cannot edit without rewriting the
	// person's file, such as a flow mapping.
	ErrLayout = errors.New("could not safely change preset.yaml; edit the file yourself")
)

// Home is one place presets live: a repository, or the person's own folder.
type Home struct {
	Repo   string // the repository, for .agent/presets
	Global string // else the folder that holds the presets themselves
}

// RoleEdit is one role as a person edits it. The lead has only targets and a prompt.
type RoleEdit struct {
	Name    string
	Mode    string
	Targets []agents.Target
	When    []string
	Prompt  string
}

// opened is a preset's files as they were read, with the folder that holds them.
type opened struct {
	preset *Preset
	source *presetSource
	files  map[string][]byte // each prompt file, by its path in the folder
	ids    map[string]fileID // which file each of those paths is, preset.yaml too
	digest string
}

// fileID is a file however its path is spelled: ./a.md, and A.md where case does not count.
type fileID struct{ dev, ino uint64 }

func identify(dir *os.File, rel string) (fileID, error) {
	in, err := openUp(dir, filepath.Clean(filepath.FromSlash(rel)))
	if err != nil {
		return fileID{}, err
	}
	defer in.Close()
	var st unix.Stat_t
	if err := unix.Fstatat(int(in.Fd()), filepath.Base(rel), &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fileID{}, err
	}
	return fileID{uint64(st.Dev), st.Ino}, nil
}

func (h Home) open(name string) (*opened, error) {
	if !ValidName(name) {
		return nil, fmt.Errorf("%q is not a usable preset name. %s", name, NameRule)
	}
	source, err := openPresetSource(h.Repo, h.Global, name, h.Repo == "")
	if err != nil {
		return nil, err
	}
	o := &opened{source: source, files: map[string][]byte{}, ids: map[string]fileID{}}
	o.preset, err = loadPreset(name, source.path, source.data, func(rel string) ([]byte, error) {
		data, err := source.read(rel)
		if err == nil {
			o.files[rel] = data
		}
		return data, err
	})
	if err != nil {
		_ = source.dir.Close()
		return nil, err
	}
	for _, rel := range append(slices.Collect(maps.Keys(o.files)), "preset.yaml") {
		if o.ids[rel], err = identify(source.dir, rel); err != nil {
			_ = source.dir.Close()
			return nil, err
		}
	}
	sum := sha256.New()
	fmt.Fprintf(sum, "%d\n%s", len(source.data), source.data)
	paths := make([]string, 0, len(o.files))
	for rel := range o.files {
		paths = append(paths, rel)
	}
	slices.Sort(paths)
	for _, rel := range paths {
		fmt.Fprintf(sum, "%d %s\n%d\n%s", len(rel), rel, len(o.files[rel]), o.files[rel])
	}
	o.digest = hex.EncodeToString(sum.Sum(nil))
	return o, nil
}

func (h Home) openAt(name, digest string) (*opened, error) {
	o, err := h.open(name)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, ErrChanged
		}
		return nil, err
	}
	if o.digest != digest {
		_ = o.source.dir.Close()
		return nil, ErrChanged
	}
	for rel := range o.files {
		// A prompt that is preset.yaml itself would put one text over the other.
		if o.ids[rel] == o.ids["preset.yaml"] {
			_ = o.source.dir.Close()
			return nil, ErrLayout
		}
	}
	return o, nil
}

// Read loads one preset with the digest an edit of it names.
func (h Home) Read(name string) (*Preset, string, error) {
	o, err := h.open(name)
	if err != nil {
		return nil, "", err
	}
	_ = o.source.dir.Close()
	return o.preset, o.digest, nil
}

// Save gives a preset its edited lead and roles. It changes the lines of the settings that differ
// and no others, so comments and settings the edit does not name stay. The new files must read back
// as exactly the wanted preset, or nothing is written.
func (h Home) Save(name, digest string, lead RoleEdit, roles []RoleEdit) error {
	o, err := h.openAt(name, digest)
	if err != nil {
		return err
	}
	defer o.source.dir.Close()
	was := o.preset
	want := &Preset{Name: name, Dir: was.Dir, LeadTargets: lead.Targets, LeadPromptPath: was.LeadPromptPath}
	data, write := o.source.data, map[string][]byte{}
	edit := func(next []byte, err error) error {
		if err == nil {
			data = next
		}
		return err
	}
	// prompt gives one role its text: into its own file, or a new one when it has none or shares it.
	prompt := func(at []string, role, path, old, text string) (string, string, error) {
		text = strings.TrimSpace(text)
		if text == old {
			return path, old, nil
		}
		uses := 0
		for _, used := range append([]Role{{PromptPath: was.LeadPromptPath}}, was.Roles...) {
			if path != "" && used.PromptPath != "" && o.ids[used.PromptPath] == o.ids[path] {
				uses++
			}
		}
		if path == "" || uses > 1 {
			if path, err = o.freePrompt(role, write); err != nil {
				return "", "", err
			}
			if err := edit(setField(data, at, "prompt", scalar(path))); err != nil {
				return "", "", err
			}
		}
		if len(text) >= presetFileLimit {
			return "", "", fmt.Errorf("the instructions for %s are over 1 MiB", role)
		}
		write[path] = []byte(text + "\n")
		return path, text, nil
	}

	if !reflect.DeepEqual(was.LeadTargets, lead.Targets) {
		if err := edit(setTargets(data, []string{"lead"}, lead.Targets)); err != nil {
			return err
		}
	}
	if want.LeadPromptPath, want.LeadPromptText, err = prompt([]string{"lead"}, "lead", was.LeadPromptPath, was.LeadPromptText, lead.Prompt); err != nil {
		return err
	}
	for _, role := range was.Roles {
		if !slices.ContainsFunc(roles, func(r RoleEdit) bool { return r.Name == role.Name }) {
			if err := edit(removeRole(data, role.Name)); err != nil {
				return err
			}
		}
	}
	for _, role := range roles {
		at := []string{"roles", role.Name}
		i := slices.IndexFunc(was.Roles, func(r Role) bool { return r.Name == role.Name })
		var old Role
		if i >= 0 {
			old = was.Roles[i]
		} else {
			if !roleName.MatchString(role.Name) {
				return fmt.Errorf("%q cannot name a helper. Use lowercase letters, digits and dashes, and start with a letter", role.Name)
			}
			if err := edit(addRole(data, role)); err != nil {
				return err
			}
			old = Role{Name: role.Name, Mode: role.Mode, Targets: role.Targets}
		}
		next := old
		next.Mode, next.Targets = role.Mode, role.Targets
		if old.Mode != role.Mode {
			if err := edit(setMode(data, at, role.Mode)); err != nil {
				return err
			}
			if role.Mode != ModeNative {
				next.Subagent = ""
			}
		}
		if !reflect.DeepEqual(old.Targets, role.Targets) {
			if err := edit(setTargets(data, at, role.Targets)); err != nil {
				return err
			}
		}
		if !slices.Equal(old.When, role.When) {
			if next.When = role.When; len(role.When) == 0 {
				next.When = nil
				err = edit(dropField(data, at, "when"))
			} else {
				err = edit(setWhen(data, at, role.When))
			}
			if err != nil {
				return err
			}
		}
		if next.PromptPath, next.PromptText, err = prompt(at, role.Name, old.PromptPath, old.PromptText, role.Prompt); err != nil {
			return err
		}
		want.Roles = append(want.Roles, next)
	}
	got, err := loadPreset(name, was.Dir, data, func(rel string) ([]byte, error) {
		if text, ok := write[rel]; ok {
			return text, nil
		}
		return o.source.read(rel)
	})
	if err != nil {
		var problem *LoadError
		if errors.As(err, &problem) && !strings.Contains(problem.Error(), "as YAML") {
			return errors.New(strings.Join(problem.Detail, " "))
		}
		return ErrLayout
	}
	if !samePreset(got, want) || len(data) > presetFileLimit {
		return ErrLayout
	}
	for rel := range write {
		if o.source.policy != nil && o.source.policy.Shadowed(o.source.repoRelative+"/"+rel) {
			return fmt.Errorf("%s would be hidden by .coopignore, so no agent could read it", rel)
		}
	}
	if !bytes.Equal(data, o.source.data) {
		write["preset.yaml"] = data
	}
	return o.replace(write, func() error {
		// Read again right before the first change: an agent can edit a project's preset too.
		if _, now, err := h.Read(name); err != nil || now != digest {
			return ErrChanged
		}
		return nil
	})
}

// replace puts every file in place or none: all are written beside their places before the first
// one moves, and a move that fails puts back the ones before it.
func (o *opened) replace(files map[string][]byte, check func() error) (err error) {
	// preset.yaml last: until then the preset reads the prompts it names now.
	order := slices.DeleteFunc(slices.Sorted(maps.Keys(files)), func(rel string) bool { return rel == "preset.yaml" })
	if _, ok := files["preset.yaml"]; ok {
		order = append(order, "preset.yaml")
	}
	var ready []*staged
	defer func() {
		for _, s := range ready {
			s.close()
		}
	}()
	for _, rel := range order {
		_, known := o.ids[rel]
		s, err := stage(o.source.dir, rel, files[rel], !known)
		if err != nil {
			return err
		}
		ready = append(ready, s)
	}
	if err := check(); err != nil {
		return err
	}
	for i, s := range ready {
		if err := s.place(); err != nil {
			for j, rel := range order[:i] {
				old, had := o.files[rel]
				if !had {
					err = errors.Join(err, unix.Unlinkat(int(ready[j].in.Fd()), ready[j].base, 0))
				} else {
					err = errors.Join(err, writeIn(o.source.dir, rel, old, false))
				}
			}
			return err
		}
	}
	return nil
}

// samePreset compares two presets as a run sees them: an empty list and none are the same.
func samePreset(a, b *Preset) bool {
	flat := func(p *Preset) []string {
		out := []string{p.LeadPromptPath, p.LeadPromptText, fmt.Sprintf("%q", texts(p.LeadTargets))}
		for _, r := range p.Roles {
			out = append(out, fmt.Sprintf("%q %q %q %q %q %q %q", r.Name, r.Mode, texts(r.Targets), r.When, r.Subagent, r.PromptPath, r.PromptText))
		}
		// A helper taken out and put back stands elsewhere in the list, and that is no difference.
		slices.Sort(out[3:])
		return out
	}
	return slices.Equal(flat(a), flat(b))
}

func texts(targets []agents.Target) []string {
	out := make([]string, len(targets))
	for i, t := range targets {
		out[i] = t.String()
	}
	return out
}

// Create makes a preset with one lead and no helpers.
func (h Home) Create(name string, lead agents.Target) error {
	text := fmt.Sprintf("# Run: coop %s\n# Learn how presets work: coop help presets\n\nlead:\n  agent: %s\n", name, scalar(lead.String()))
	return h.create(name, map[string][]byte{"preset.yaml": []byte(text)})
}

// Copy makes a new preset from another one's files: preset.yaml and the prompts it names.
func (h Home) Copy(name string, from Home, source, digest string) error {
	o, err := from.openAt(source, digest)
	if err != nil {
		return err
	}
	_ = o.source.dir.Close()
	files := map[string][]byte{"preset.yaml": renamed(o.source.data, source, name)}
	for rel, data := range o.files {
		files[rel] = data
	}
	return h.create(name, files)
}

// renamed corrects the commands a preset's comments show.
func renamed(data []byte, from, to string) []byte {
	shown := regexp.MustCompile(`(?m)^(\s*#.*\bcoop (?:loop |presets )?)` + regexp.QuoteMeta(from) + `(\s|$)`)
	return shown.ReplaceAll(data, []byte("${1}"+strings.ReplaceAll(to, "$", "$$")+"${2}"))
}

// folder opens the folder that holds the presets, through no link inside a repository.
func (h Home) folder(create bool) (*os.File, *shadowpath.Snapshot, error) {
	if h.Repo == "" {
		if create {
			if err := os.MkdirAll(h.Global, 0o700); err != nil {
				return nil, nil, err
			}
		}
		real, err := filepath.EvalSymlinks(h.Global)
		if err != nil {
			return nil, nil, err
		}
		dir, err := safefile.OpenRoot(real)
		return dir, nil, err
	}
	real, err := filepath.EvalSymlinks(h.Repo)
	if err != nil {
		return nil, nil, err
	}
	root, err := safefile.OpenRoot(real)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	if create {
		if err := makeDirs(root, filepath.FromSlash(Dir)); err != nil {
			return nil, nil, err
		}
	}
	return shadowpath.OpenTree(root, real, filepath.FromSlash(Dir))
}

func (h Home) create(name string, files map[string][]byte) (err error) {
	if !ValidName(name) {
		return fmt.Errorf("%q is not a usable preset name. %s", name, NameRule)
	}
	if _, err := loadPreset(name, name, files["preset.yaml"], func(rel string) ([]byte, error) {
		if data, ok := files[rel]; ok {
			return data, nil
		}
		return nil, os.ErrNotExist
	}); err != nil {
		return err
	}
	parent, policy, err := h.folder(true)
	if err != nil {
		return err
	}
	defer parent.Close()
	for rel := range files {
		if policy != nil && policy.Shadowed(filepath.ToSlash(filepath.Join(filepath.FromSlash(Dir), name, rel))) {
			return errors.New("the project's .coopignore hides this preset, so no agent could use it")
		}
	}
	if err := unix.Mkdirat(int(parent.Fd()), name, 0o755); err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("a preset or folder named %q is already there", name)
		}
		return err
	}
	dir, err := safefile.OpenDir(parent, name)
	if err != nil {
		return err
	}
	defer dir.Close()
	defer func() {
		if err != nil {
			removeFiles(parent, dir, name, files)
		}
	}()
	for rel, data := range files {
		if rel != "preset.yaml" {
			// Two spellings of one path write it twice, with the same text.
			if err := writeIn(dir, rel, data, false); err != nil {
				return err
			}
		}
	}
	// Last, so a create that stops half way never looks like a preset.
	return writeIn(dir, "preset.yaml", files["preset.yaml"], true)
}

// Rename gives a preset's folder another name.
func (h Home) Rename(name, digest, to string) error {
	if !ValidName(to) {
		return fmt.Errorf("%q is not a usable preset name. %s", to, NameRule)
	}
	o, err := h.openAt(name, digest)
	if err != nil {
		return err
	}
	defer o.source.dir.Close()
	parent, policy, err := h.folder(false)
	if err != nil {
		return err
	}
	defer parent.Close()
	if policy != nil && policy.Shadowed(Dir+"/"+to+"/preset.yaml") {
		return errors.New("the project's .coopignore hides this name, so no agent could use the preset")
	}
	if _, err := safefile.LstatMode(parent, to); err == nil {
		return fmt.Errorf("a preset or folder named %q is already there", to)
	}
	if err := unix.Renameat(int(parent.Fd()), name, int(parent.Fd()), to); err != nil {
		return err
	}
	if next := renamed(o.source.data, name, to); !bytes.Equal(next, o.source.data) {
		return writeIn(o.source.dir, "preset.yaml", next, false)
	}
	return nil
}

// Delete removes a preset's own files. A file it does not name stays, with its folder.
func (h Home) Delete(name, digest string) error {
	o, err := h.openAt(name, digest)
	if err != nil {
		return err
	}
	defer o.source.dir.Close()
	parent, _, err := h.folder(false)
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := unix.Unlinkat(int(o.source.dir.Fd()), "preset.yaml", 0); err != nil {
		return err
	}
	removeFiles(parent, o.source.dir, name, o.files)
	return nil
}

func removeFiles(parent, dir *os.File, name string, files map[string][]byte) {
	for rel := range files {
		in, base := dir, filepath.FromSlash(rel)
		if sub := filepath.Dir(base); sub != "." {
			opened, err := safefile.OpenDir(dir, sub)
			if err != nil {
				continue
			}
			in, base = opened, filepath.Base(base)
		}
		_ = unix.Unlinkat(int(in.Fd()), base, 0)
		if in != dir {
			_ = in.Close()
		}
	}
	// Only an empty folder goes.
	for rel := range files {
		for sub := filepath.Dir(filepath.FromSlash(rel)); sub != "."; sub = filepath.Dir(sub) {
			if up, err := openUp(dir, sub); err == nil {
				_ = unix.Unlinkat(int(up.Fd()), filepath.Base(sub), unix.AT_REMOVEDIR)
				_ = up.Close()
			}
		}
	}
	_ = unix.Unlinkat(int(parent.Fd()), name, unix.AT_REMOVEDIR)
}

func openUp(dir *os.File, rel string) (*os.File, error) {
	if up := filepath.Dir(rel); up != "." {
		return safefile.OpenDir(dir, up)
	}
	return safefile.CloneDir(dir)
}

func makeDirs(root *os.File, rel string) error {
	at := ""
	for _, part := range strings.Split(filepath.Clean(rel), string(filepath.Separator)) {
		up, err := openUp(root, filepath.Join(at, part))
		if err != nil {
			return err
		}
		err = unix.Mkdirat(int(up.Fd()), part, 0o755)
		_ = up.Close()
		if err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		at = filepath.Join(at, part)
	}
	return nil
}

// writeIn replaces one file under dir as a whole, or makes it.
func writeIn(dir *os.File, rel string, data []byte, fresh bool) error {
	s, err := stage(dir, rel, data, fresh)
	if err != nil {
		return err
	}
	defer s.close()
	return s.place()
}

// staged is a written file that waits beside its place.
type staged struct {
	in        *os.File
	tmp, base string
}

func (s *staged) place() error {
	if err := unix.Renameat(int(s.in.Fd()), s.tmp, int(s.in.Fd()), s.base); err != nil {
		return err
	}
	s.tmp = ""
	return nil
}

func (s *staged) close() {
	if s.tmp != "" {
		_ = unix.Unlinkat(int(s.in.Fd()), s.tmp, 0)
	}
	_ = s.in.Close()
}

// stage writes one file beside its place under dir. No folder on the way may be a link, and a link
// at the file's own place is refused, so a box that can write this folder cannot send the text
// anywhere else.
func stage(dir *os.File, rel string, data []byte, fresh bool) (_ *staged, err error) {
	rel = filepath.Clean(filepath.FromSlash(rel))
	if up := filepath.Dir(rel); up != "." {
		if err := makeDirs(dir, up); err != nil {
			return nil, err
		}
	}
	in, err := openUp(dir, rel)
	if err != nil {
		return nil, err
	}
	s := &staged{in: in, base: filepath.Base(rel)}
	defer func() {
		if err != nil {
			s.close()
		}
	}()
	mode := os.FileMode(0o644)
	switch was, err := safefile.LstatMode(in, s.base); {
	case err == nil && (fresh || !was.IsRegular()):
		return nil, fmt.Errorf("%s is already there", filepath.ToSlash(rel))
	case err == nil:
		mode = was.Perm()
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	tmp := fmt.Sprintf(".%s.coop-%d.tmp", s.base, os.Getpid())
	fd, err := unix.Openat(int(in.Fd()), tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	s.tmp = tmp
	file := os.NewFile(uintptr(fd), tmp)
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Chmod(mode), file.Sync(), file.Close()); err != nil {
		return nil, err
	}
	return s, nil
}

// freePrompt names a prompt file for a role that has none of its own, never one that is there.
func (o *opened) freePrompt(role string, taken map[string][]byte) (string, error) {
	for i := 1; i < 10; i++ {
		rel := "roles/" + role + ".md"
		if i > 1 {
			rel = fmt.Sprintf("roles/%s-%d.md", role, i)
		}
		if _, used := taken[rel]; used {
			continue
		}
		roles, err := safefile.OpenDir(o.source.dir, "roles")
		if errors.Is(err, os.ErrNotExist) {
			return rel, nil
		} else if err != nil {
			return "", ErrLayout
		}
		_, err = safefile.LstatMode(roles, filepath.Base(rel))
		_ = roles.Close()
		if errors.Is(err, os.ErrNotExist) {
			return rel, nil
		}
	}
	return "", ErrLayout
}

// yamlFile is preset.yaml as lines, with the nodes that say where each setting is.
type yamlFile struct {
	lines []string
	root  *yaml.Node
}

func readYAML(data []byte) (*yamlFile, error) {
	// yaml counts these as line ends, and the lines here would then be other ones.
	if strings.ContainsAny(string(data), "\r\u0085\u2028\u2029") {
		return nil, ErrLayout
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil || len(doc.Content) != 1 || !blockMap(doc.Content[0]) {
		return nil, ErrLayout
	}
	return &yamlFile{lines: strings.Split(strings.TrimSuffix(string(data), "\n"), "\n"), root: doc.Content[0]}, nil
}

func (f *yamlFile) bytes() []byte { return []byte(strings.Join(f.lines, "\n") + "\n") }

func blockMap(n *yaml.Node) bool {
	return n != nil && n.Kind == yaml.MappingNode && n.Style&yaml.FlowStyle == 0 && len(n.Content) > 0
}

// entry is one key of a mapping: its lines, from 1, with the last one its value takes.
type entry struct {
	key, value  *yaml.Node
	first, last int
}

func (f *yamlFile) find(path []string) (entry, bool) {
	in, end := f.root, len(f.lines)
	var found entry
	for _, name := range path {
		if !blockMap(in) {
			return entry{}, false
		}
		at := -1
		for i := 0; i+1 < len(in.Content); i += 2 {
			if in.Content[i].Value == name {
				at = i
			}
		}
		if at < 0 {
			return entry{}, false
		}
		if at+2 < len(in.Content) {
			end = in.Content[at+2].Line - 1
		}
		found = entry{key: in.Content[at], value: in.Content[at+1], first: in.Content[at].Line}
		// What stands between two settings belongs to the second one.
		for end > found.first && f.empty(end) {
			end--
		}
		found.last, in = end, found.value
	}
	return found, found.first >= 1 && found.last <= len(f.lines) && f.indentOf(found) >= 0
}

func (f *yamlFile) empty(line int) bool {
	text := strings.TrimSpace(f.lines[line-1])
	return text == "" || text[0] == '#'
}

// indentOf is how far a key is set in, or -1 when something else stands before it on its line.
func (f *yamlFile) indentOf(e entry) int {
	line, column := f.lines[e.first-1], e.key.Column-1
	if column < 0 || column > len(line) || strings.Trim(line[:column], " ") != "" {
		return -1
	}
	return column
}

func (f *yamlFile) replace(first, last int, lines ...string) {
	f.lines = slices.Concat(f.lines[:first-1], lines, f.lines[last:])
}

// setField writes one setting of a mapping: over its own lines, or after the mapping's last one.
func setField(data []byte, at []string, key, value string) ([]byte, error) {
	f, err := readYAML(data)
	if err != nil {
		return nil, err
	}
	if e, ok := f.find(append(slices.Clone(at), key)); ok {
		line := strings.Repeat(" ", f.indentOf(e)) + key + ":" + spaced(value)
		comment := e.value.LineComment
		if comment == "" {
			comment = e.key.LineComment
		}
		if comment != "" && !strings.Contains(value, "\n") {
			line += " " + comment
		}
		f.replace(e.first, e.last, strings.Split(line, "\n")...)
		return f.bytes(), nil
	}
	in, ok := f.find(at)
	if !ok || !blockMap(in.value) {
		return nil, ErrLayout
	}
	line := strings.Repeat(" ", in.value.Content[0].Column-1) + key + ":" + spaced(value)
	f.replace(in.last+1, in.last, strings.Split(line, "\n")...)
	return f.bytes(), nil
}

func spaced(value string) string {
	if strings.HasPrefix(value, "\n") {
		return value
	}
	return " " + value
}

// dropField removes one setting with the comment right above it. One that is not there is fine.
func dropField(data []byte, at []string, key string) ([]byte, error) {
	f, err := readYAML(data)
	if err != nil {
		return nil, err
	}
	e, ok := f.find(append(slices.Clone(at), key))
	if !ok {
		return data, nil
	}
	f.replace(f.commented(e), e.last)
	return f.bytes(), nil
}

// commented is the first line of the comment that stands right above a setting, at its indent.
func (f *yamlFile) commented(e entry) int {
	first, start := e.first, strings.Repeat(" ", f.indentOf(e))+"#"
	for first > 1 && strings.HasPrefix(f.lines[first-2], start) {
		first--
	}
	return first
}

// setMode changes a role's mode, with what only the old mode allows. A comment on the old mode
// would describe the wrong one, so it goes too.
func setMode(data []byte, at []string, mode string) ([]byte, error) {
	f, err := readYAML(data)
	if err != nil {
		return nil, err
	}
	e, ok := f.find(append(slices.Clone(at), "mode"))
	if !ok {
		return nil, ErrLayout
	}
	f.replace(f.commented(e), e.last, strings.Repeat(" ", f.indentOf(e))+"mode: "+mode)
	data = f.bytes()
	drop := []string{}
	if mode != ModeDelegate {
		drop = append(drop, "commit", "concurrent")
	}
	if mode != ModeNative {
		drop = append(drop, "subagent")
	}
	for _, key := range drop {
		if data, err = dropField(data, at, key); err != nil {
			return nil, err
		}
	}
	return data, nil
}

func setTargets(data []byte, at []string, targets []agents.Target) ([]byte, error) {
	f, err := readYAML(data)
	if err != nil {
		return nil, err
	}
	e, ok := f.find(append(slices.Clone(at), "agent"))
	if !ok || len(targets) == 0 {
		return nil, ErrLayout
	}
	if next, ok := setItems(data, append(slices.Clone(at), "agent"), texts(targets)); ok {
		return next, nil
	}
	return setField(data, at, "agent", targetsYAML(targets, e.value.Kind == yaml.SequenceNode))
}

// setItems changes the items that differ in a list that has one to a line, so the comments of the
// others stay. It is only for a list that keeps its length; ok is false when it changed nothing.
func setItems(data []byte, at, want []string) (_ []byte, ok bool) {
	list := func(data []byte) (*yamlFile, []*yaml.Node) {
		f, err := readYAML(data)
		if err != nil {
			return nil, nil
		}
		e, ok := f.find(at)
		if !ok || e.value.Kind != yaml.SequenceNode || e.value.Style&yaml.FlowStyle != 0 || len(e.value.Content) != len(want) {
			return nil, nil
		}
		return f, e.value.Content
	}
	f, items := list(data)
	for i, item := range items {
		if item.Value == want[i] {
			continue
		}
		start := strings.Repeat(" ", max(item.Column-3, 0)) + "- "
		if item.Kind != yaml.ScalarNode || !strings.HasPrefix(f.lines[item.Line-1], start) || len(start) != item.Column-1 {
			return nil, false
		}
		line := start + scalar(want[i])
		if item.LineComment != "" {
			line += " " + item.LineComment
		}
		f.lines[item.Line-1] = line
	}
	if len(items) == 0 {
		return nil, false
	}
	// An item over several lines leaves its rest behind, and then the list reads as another one.
	next := f.bytes()
	_, now := list(next)
	for i, item := range now {
		if item.Value != want[i] {
			return nil, false
		}
	}
	return next, len(now) > 0
}

func targetsYAML(targets []agents.Target, list bool) string {
	parts := make([]string, len(targets))
	for i, t := range targets {
		parts[i] = scalar(t.String())
	}
	if len(parts) == 1 && !list {
		return parts[0]
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func setWhen(data []byte, at []string, when []string) ([]byte, error) {
	f, err := readYAML(data)
	if err != nil {
		return nil, err
	}
	in, ok := f.find(at)
	if !ok || !blockMap(in.value) {
		return nil, ErrLayout
	}
	if next, ok := setItems(data, append(slices.Clone(at), "when"), when); ok {
		return next, nil
	}
	return setField(data, at, "when", whenYAML(when, in.value.Content[0].Column-1))
}

// whenYAML writes the hints on one line, or one to a line when that would be long.
func whenYAML(when []string, indent int) string {
	parts := make([]string, len(when))
	for i, hint := range when {
		parts[i] = scalar(hint)
	}
	if line := "[" + strings.Join(parts, ", ") + "]"; indent+len(line) < 90 {
		return line
	}
	return "\n" + strings.Repeat(" ", indent+2) + "- " + strings.Join(parts, "\n"+strings.Repeat(" ", indent+2)+"- ")
}

func removeRole(data []byte, name string) ([]byte, error) {
	f, err := readYAML(data)
	if err != nil {
		return nil, err
	}
	roles, ok := f.find([]string{"roles"})
	e, has := f.find([]string{"roles", name})
	if !ok || !has {
		return nil, ErrLayout
	}
	first := f.commented(e)
	if len(roles.value.Content) == 2 {
		first = roles.first
	}
	last := e.last
	// One blank line between what is left, not two.
	for last < len(f.lines) && strings.TrimSpace(f.lines[last]) == "" && (first == 1 || strings.TrimSpace(f.lines[first-2]) == "") {
		last++
	}
	f.replace(first, last)
	return f.bytes(), nil
}

func addRole(data []byte, role RoleEdit) ([]byte, error) {
	if len(role.Targets) == 0 {
		return nil, fmt.Errorf("choose an agent for %s", role.Name)
	}
	f, err := readYAML(data)
	if err != nil {
		return nil, err
	}
	block := func(indent string) []string {
		return []string{indent + role.Name + ":", indent + "  mode: " + role.Mode, indent + "  agent: " + targetsYAML(role.Targets, false)}
	}
	roles, ok := f.find([]string{"roles"})
	switch {
	case !ok:
		f.lines = slices.Concat(f.lines, []string{"", "roles:"}, block("  "))
	case blockMap(roles.value):
		f.replace(roles.last+1, roles.last, append([]string{""}, block(strings.Repeat(" ", roles.value.Content[0].Column-1))...)...)
	case roles.value.Tag == "!!null" && roles.value.Value == "":
		f.replace(roles.last+1, roles.last, block("  ")...)
	default:
		return nil, ErrLayout
	}
	return f.bytes(), nil
}

var plainScalar = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9 _./:+@-]*[A-Za-z0-9]$`)

// scalar writes a text so it reads back as itself, inside a [list] too: plain where that is safe.
func scalar(text string) string {
	var read any
	if plainScalar.MatchString(text) && !strings.Contains(text, ": ") && yaml.Unmarshal([]byte(text), &read) == nil && read == text {
		return text
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(text)
	return strings.TrimSpace(out.String())
}
