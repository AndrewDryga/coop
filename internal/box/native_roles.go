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
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runfiles"
	"github.com/AndrewDryga/coop/internal/safefile"
)

type personalFile struct {
	Data       []byte
	Executable bool `json:",omitempty"`
}

// The first role receipts and drafts stored bytes directly. These records
// predate executable skills, so reading one cannot enable execution.
func (f *personalFile) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && (data[0] == '"' || bytes.Equal(data, []byte("null"))) {
		*f = personalFile{}
		return json.Unmarshal(data, &f.Data)
	}
	type record personalFile
	return json.Unmarshal(data, (*record)(f))
}

func (f personalFile) mode() os.FileMode {
	if f.Executable {
		return 0700
	}
	return 0600
}

func (f personalFile) version(exists bool) string {
	hash := personalHash(f.Data, exists)
	if f.Executable {
		return hash + "+x"
	}
	return hash
}

// Only home/ is mounted. The owner, accepted definitions and saved proposals
// live beside it. In particular, upgrading never endorses files found in home/.
type personalSnapshot struct {
	Owner nativeHomeOwner
	Files map[string]personalFile
	// A loose file stays where its author put it, even after a refusal.
	Seen      map[string]string
	LastDraft string
}

type personalDraft struct {
	Owner nativeHomeOwner
	Base  map[string]string
	Files map[string]personalFile
}

type personalFolder struct {
	cfg      *config.Config
	owner    nativeHomeOwner
	parts    []string
	dir, sub string
	kind     string
}

func personalRoleFolder(cfg *config.Config, d historyDomain, provider, account string, editor bool) personalFolder {
	a, _ := agents.Get(provider)
	sub := strings.TrimPrefix(a.NativeSubagents().HomeDir, agents.HomeDir(provider)+"/")
	if account == "" {
		account = config.DefaultProfile
	}
	parts := []string{provider, "native-homes", account, d.key()}
	if editor {
		account = ""
		parts = []string{provider, "acp-homes", d.key()}
	}
	return personalFolder{cfg, d.owner(provider, account, editor), parts, filepath.Join(cfg.ConfigDir, filepath.Join(parts...)), sub, "roles"}
}

// Each folder has an independent accepted version and draft queue.
func (h personalFolder) folders() []personalFolder {
	all := []personalFolder{h}
	provider, ok := agents.Get(h.owner.Provider)
	if !ok {
		return all
	}
	if provider.SkillsCapable() {
		h.sub, h.kind = "skills", "skills"
		all = append(all, h)
	}
	if inputs, ok := provider.(agents.PersonalInputs); ok {
		for _, name := range inputs.PersonalInputDirs() {
			h.sub, h.kind = name, name
			all = append(all, h)
		}
	}
	return all
}

// Review a single file at the root of a history home, or the separate
// configuration folder when an adapter has one. Never import broker state.
func (h personalFolder) settings() personalFolder {
	a, _ := agents.Get(h.owner.Provider)
	h.kind, h.sub = "settings", filepath.Join("home", filepath.Dir(a.(agents.ReviewedSettings).SettingsFile()))
	return h
}

func (h personalFolder) preferences(a agents.ConversationSettings) personalFolder {
	state, _, _ := a.ConversationStorage()
	h.kind, h.sub = "preferences", filepath.Join("home", state)
	return h
}

func (h personalFolder) privateSettings() bool {
	return h.kind == "settings" || h.kind == "preferences"
}

func (h personalFolder) nestedSettings() bool { return h.kind == "settings" && h.sub != "home" }
func (h personalFolder) grouped() bool {
	return h.kind == "skills" || h.kind == "hooks" || h.nestedSettings()
}

func (h personalFolder) approvedFile() string { return "approved-" + h.kind + ".json" }
func (h personalFolder) draftPrefix() string  { return strings.TrimSuffix(h.kind, "s") + "-draft-" }

// read is also used on the launch path. Atomic replacement lets launches
// carry on with the last approved version while a person reads a review.
func (h personalFolder) read() (personalSnapshot, error) {
	var snapshot personalSnapshot
	found, err := config.ReadRecord(filepath.Join(h.dir, h.approvedFile()), &snapshot)
	if err != nil {
		return snapshot, err
	}
	if found && (snapshot.Owner != h.owner || snapshot.Files == nil || snapshot.Seen == nil) {
		return snapshot, errors.New("invalid or mismatched personal file record")
	}
	if !found {
		snapshot = personalSnapshot{Owner: h.owner, Files: make(map[string]personalFile), Seen: make(map[string]string)}
	}
	return snapshot, nil
}

func (h personalFolder) update(ctx context.Context, f func(*accountAuthorityRoot, personalSnapshot) error) error {
	if !h.owner.ACP {
		release, err := lockAccountHomes(ctx, HistoryAccountRoot(h.cfg, h.owner.Provider, h.owner.Account), false)
		if err != nil {
			return err
		}
		defer release()
	}
	root, err := openPrivateAccountTree(h.cfg.ConfigDir, h.parts...)
	if err != nil {
		return err
	}
	defer root.close()
	lock, err := root.lock(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	var owner nativeHomeOwner
	ok, err := config.ReadRecord(filepath.Join(root.path, "owner.json"), &owner)
	if err != nil {
		return err
	}
	if !ok || owner != h.owner {
		return ErrHostFilesChanged
	}
	snapshot, err := h.read()
	if err != nil {
		return err
	}
	return f(root, snapshot)
}

func personalHash(data []byte, exists bool) string {
	if !exists {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func readPersonalFile(dir *os.File, name string, limit int) (personalFile, error) {
	f, err := safefile.OpenRegular(dir, name)
	if err != nil {
		return personalFile{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return personalFile{}, err
	}
	data, err := safefile.ReadAtMost(f, int64(limit)+1, info.Size())
	if err != nil {
		return personalFile{}, err
	}
	if len(data) > limit {
		return personalFile{}, fmt.Errorf("file exceeds %d MiB", limit>>20)
	}
	return personalFile{Data: data, Executable: info.Mode()&0111 != 0}, nil
}

// Never interpret a partial listing as a deletion. Role folders can contain
// groups of definitions, so keep their relative names in the private copy.
func (h personalFolder) readPersonalFiles(root *os.File) (map[string]personalFile, error) {
	return h.readInputs(root, "")
}

func (h personalFolder) readInputs(root *os.File, generated string) (map[string]personalFile, error) {
	out := map[string]personalFile{}
	if h.kind == "preferences" || h.kind == "settings" && h.sub == "home" {
		path := "settings.json"
		if h.kind == "settings" {
			provider, _ := agents.Get(h.owner.Provider)
			path = provider.(agents.ReviewedSettings).SettingsFile()
		}
		data, err := readPersonalFile(root, path, 4<<20)
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out[path] = data
		return out, nil
	}
	var bundled, settings string
	limit := maxOwnAgentFileBytes
	if h.kind == "settings" {
		// An independent RO preset or an editable personal folder covers
		// the provider's agent definitions. Never import its mountpoint.
		provider, _ := agents.Get(h.owner.Provider)
		bundled = filepath.Base(provider.NativeSubagents().HomeDir)
		settings = filepath.Base(provider.(agents.ReviewedSettings).SettingsFile())
		limit = 4 << 20
	}
	if h.kind == "skills" {
		provider, _ := agents.Get(h.owner.Provider)
		if b, ok := provider.(agents.BundledSkills); ok {
			bundled = b.BundledSkillsDir()
		}
	}
	maximum, budget := maxOwnAgentFiles, 8<<20
	if h.kind == "plugins" {
		// Marketplace archives contain many small files and bundled executables.
		maximum, budget, limit = 16384, 128<<20, 32<<20
	}
	count, total := 0, 0
	var visit func(*os.File, string, int) error
	visit = func(dir *os.File, prefix string, depth int) error {
		if depth > maxHostFileDepth {
			return errors.New("personal provider folders are too deeply nested")
		}
		// Read one overflow entry as well as the possible bundled folder.
		entries, err := dir.ReadDir(maximum + 2)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			// Some clients install bundled skills at startup. Refresh them
			// in the launch copy without offering them as personal changes.
			if depth == 0 {
				if name == bundled || name == generated {
					continue
				}
				if settings != "" {
					if sameHostFile(name, bundled) || sameHostFile(name, settings) && (name != settings || !entry.Type().IsRegular()) {
						return errors.New("invalid configuration mountpoint")
					}
				}
			}
			count++
			if count > maximum {
				return fmt.Errorf("more than %d personal files", maximum)
			}
			if !utf8.ValidString(name) {
				return errors.New("a personal file name is not UTF-8")
			}
			path := filepath.Join(prefix, name)
			if entry.IsDir() {
				child, err := safefile.OpenDir(dir, name)
				if err != nil {
					return err
				}
				err = visit(child, path, depth+1)
				child.Close()
				if err != nil {
					return err
				}
				continue
			}
			data, err := readPersonalFile(dir, name, limit)
			if err != nil {
				return fmt.Errorf("read personal file %q: %w", path, err)
			}
			total += len(data.Data)
			if total > budget {
				return fmt.Errorf("personal files exceed %d MiB", budget>>20)
			}
			out[path] = data
		}
		return nil
	}
	return out, visit(root, "", 0)
}

func (h personalFolder) loose() (map[string]personalFile, error) {
	root, err := safefile.OpenRoot(filepath.Join(h.dir, "home"))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if h.kind == "plugins" {
		files, err := h.pluginFiles(root)
		return pluginManifest(files), err
	}
	if h.kind == "settings" && h.sub == "home" {
		provider, _ := agents.Get(h.owner.Provider)
		a := provider.(agents.ReviewedSettings)
		path := a.SettingsFile()
		data, err := readPersonalFile(root, path, 4<<20)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		var seed string
		if _, err := config.ReadRecord(filepath.Join(h.dir, "settings-default.json"), &seed); err != nil {
			return nil, err
		}
		if personalHash(data.Data, true) == seed || string(data.Data) == a.DefaultSettings(Workdir(h.cfg, h.owner.Project)) {
			return nil, nil
		}
		return map[string]personalFile{path: data}, nil
	}
	sub := h.sub
	if h.privateSettings() {
		sub = strings.TrimPrefix(sub, "home/")
	}
	dir, err := safefile.OpenDir(root, sub)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	files, err := h.readPersonalFiles(dir)
	if err == nil && h.kind == "preferences" {
		if data, ok := files["settings.json"]; ok {
			a, _ := agents.Get(h.owner.Provider)
			body, err := a.(agents.ConversationSettings).ConversationPreferences(data.Data, Workdir(h.cfg, h.owner.Project))
			if err == nil && len(body) == 0 {
				return nil, nil
			}
		}
	}
	if err == nil && h.nestedSettings() {
		// Older generated file mounts may leave an empty placeholder.
		provider, _ := agents.Get(h.owner.Provider)
		file := filepath.Base(provider.(agents.ReviewedSettings).SettingsFile())
		if len(files[file].Data) == 0 {
			delete(files, file)
		}
	}
	return files, err
}

// A skill and its supporting scripts form a unit. A dedicated settings
// folder can likewise hold both a server definition and its helpers.
func (h personalFolder) group(path string) string {
	if h.nestedSettings() || h.kind == "hooks" {
		return h.sub
	}
	if h.kind == "skills" {
		name, _, _ := strings.Cut(path, "/")
		return name
	}
	return path
}

func (h personalFolder) versions(files map[string]personalFile) map[string]string {
	versions := map[string]string{}
	if !h.grouped() {
		for path, file := range files {
			versions[path] = file.version(true)
		}
		return versions
	}
	groups := map[string]map[string]string{}
	for path, file := range files {
		group := h.group(path)
		if groups[group] == nil {
			groups[group] = map[string]string{}
		}
		groups[group][path] = file.version(true)
	}
	for group, entries := range groups {
		data, _ := json.Marshal(entries)
		versions[group] = personalHash(data, true)
	}
	return versions
}

// Save only changes from this launch. Each box gets its own proposal, including
// when another box saved first or the owner approved a newer definition.
func (h personalFolder) save(ctx context.Context, before personalSnapshot, dir string) error {
	return h.saveInputs(ctx, before, dir, "")
}
func (h personalFolder) saveInputs(ctx context.Context, before personalSnapshot, dir, generated string) error {
	root, err := safefile.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	after, err := h.readInputs(root, generated)
	if err != nil {
		return err
	}
	// A read-only generated mount can leave an empty mountpoint behind.
	if generated != "" {
		delete(after, generated)
		if old, exists := before.Files[generated]; exists {
			after[generated] = old
		}
	}
	return h.saveChanges(ctx, before, after)
}

func (h personalFolder) saveChanges(ctx context.Context, before personalSnapshot, after map[string]personalFile) error {
	draft := personalDraft{h.owner, map[string]string{}, map[string]personalFile{}}
	versions := h.versions(before.Files)
	for path, data := range after {
		if old, ok := before.Files[path]; !ok || old.Executable != data.Executable || !bytes.Equal(old.Data, data.Data) {
			draft.Base[path] = versions[h.group(path)]
			draft.Files[path] = data
		}
	}
	for path := range before.Files {
		if _, ok := after[path]; !ok {
			draft.Base[path] = versions[h.group(path)]
		}
	}
	h.leaveOutEmpty(&draft, before.Files)
	if len(draft.Base) == 0 {
		return nil
	}
	body, err := json.Marshal(draft)
	if err != nil {
		return err
	}
	return h.update(ctx, func(root *accountAuthorityRoot, approved personalSnapshot) error {
		id := h.draftPrefix() + randid.Hex(8) + ".json"
		// Several boxes can make the same change, such as installing one plugin catalog. Fold
		// identical proposals without merging edits from different bases.
		entries, err := os.ReadDir(h.dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.Name() != approved.LastDraft && strings.HasPrefix(e.Name(), h.draftPrefix()) && strings.HasSuffix(e.Name(), ".json") {
				data, err := os.ReadFile(filepath.Join(h.dir, e.Name()))
				if err != nil {
					return err
				}
				if bytes.Equal(data, body) {
					return nil
				}
			}
		}
		if h.privateSettings() {
			// The exact file a person reads stays outside every mounted home.
			if h.sub != "home" {
				dir := filepath.Join(root.path, id+".raw")
				if err := os.Mkdir(dir, 0700); err != nil {
					return err
				}
				if err := seedPersonalFiles(dir, draft.Files); err != nil {
					return err
				}
			} else {
				for _, file := range draft.Files {
					if err := writeAccountPrivate(root, id+".raw", file.Data); err != nil {
						return err
					}
				}
			}
		}
		return writeAccountPrivate(root, id, body)
	})
}

// settled is whether everything the draft proposes is what is accepted already, such as the same
// change approved from another box.
func (d personalDraft) settled(accepted map[string]personalFile) bool {
	for path := range d.Base {
		data, present := d.Files[path]
		old, exists := accepted[path]
		if data.version(present) != old.version(exists) {
			return false
		}
	}
	return true
}

// leaveOutEmpty takes new empty files out of a settings proposal: a program's own marker, such as
// Antigravity's .migrated, starts nothing and gives a person nothing to decide.
func (h personalFolder) leaveOutEmpty(draft *personalDraft, accepted map[string]personalFile) {
	if !h.privateSettings() {
		return
	}
	for path, file := range draft.Files {
		if _, exists := accepted[path]; !exists && len(file.Data) == 0 {
			delete(draft.Files, path)
			delete(draft.Base, path)
		}
	}
}

// settingsHold says which kinds of settings a JSON file has, in fixed words: its values and the
// names a program chose can hold credentials, so neither is repeated.
func settingsHold(data []byte) []string {
	var doc any
	if json.Unmarshal(data, &doc) != nil {
		return []string{"Not a JSON file"}
	}
	kinds := []struct{ says, keys string }{
		{"Commands", " command commands args exec statusline apikeyhelper "},
		{"MCP servers", " mcpservers mcp_servers servers "},
		{"Hooks", " hooks "},
		{"Plugins", " plugins enabledplugins "},
		{"Environment variables", " env "},
		{"Tool permissions", " permissions "},
	}
	found := make([]bool, len(kinds))
	var walk func(any)
	walk = func(value any) {
		switch value := value.(type) {
		case map[string]any:
			for key, inner := range value {
				for i, kind := range kinds {
					if !strings.Contains(key, " ") && strings.Contains(kind.keys, " "+strings.ToLower(key)+" ") {
						found[i] = true
					}
				}
				walk(inner)
			}
		case []any:
			for _, inner := range value {
				walk(inner)
			}
		}
	}
	walk(doc)
	var notes []string
	for i, kind := range kinds {
		if found[i] {
			notes = append(notes, kind.says)
		}
	}
	if len(notes) == 0 {
		return []string{"Other settings"}
	}
	return notes
}

type personalReview struct {
	seen  map[string]string
	home  personalFolder
	id    string
	draft personalDraft
}

func (h personalFolder) review(repo string, snapshot personalSnapshot) (HostFilesReview, error) {
	r := HostFilesReview{Repo: repo}
	source := &personalReview{home: h}
	entries, err := os.ReadDir(h.dir)
	if err != nil {
		return r, err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), h.draftPrefix()) && strings.HasSuffix(e.Name(), ".json") {
			if e.Name() == snapshot.LastDraft {
				continue
			}
			source.id = e.Name()
			found, err := config.ReadRecord(filepath.Join(h.dir, e.Name()), &source.draft)
			if err != nil {
				return r, err
			}
			if !found || source.draft.Owner != h.owner || len(source.draft.Base) == 0 {
				return r, ErrHostFilesChanged
			}
			h.leaveOutEmpty(&source.draft, snapshot.Files)
			if len(source.draft.Base) == 0 || source.draft.settled(snapshot.Files) || h.pluginCounters(source.draft) {
				source = &personalReview{home: h}
				continue
			}
			break
		}
	}
	versions := h.versions(snapshot.Files)
	if source.id == "" {
		files, err := h.loose()
		if err != nil {
			// A damaged legacy folder must neither suggest deletions nor block
			// approval of unrelated access. Preserve every original in place.
			key := personalHash([]byte(err.Error()), true)
			if snapshot.Seen["."] != key {
				r.personal = source
				r.Changes = []HostFileChange{{Path: h.sub, Box: h.kind + "-" + personalHash([]byte(h.dir), true), Origin: h.owner.Provider,
					Operation: "modify", CandidateSHA256: key, Trigger: "Personal " + h.kind + " from an earlier session",
					Refused: "Could not read the complete folder. Existing files are unchanged. " + err.Error()}}
			}
			return r, nil
		}
		source.draft = personalDraft{h.owner, map[string]string{}, map[string]personalFile{}}
		source.seen = h.versions(files)
		for path, data := range files {
			group := h.group(path)
			old, exists := snapshot.Files[path]
			if source.seen[group] != snapshot.Seen[group] && data.version(true) != old.version(exists) {
				source.draft.Base[path] = versions[group]
				source.draft.Files[path] = data
			}
		}
		for path := range snapshot.Files {
			group := h.group(path)
			// The loose group is one complete version, including files it omits.
			if _, ok := files[path]; !ok && snapshot.Seen[group] != source.seen[group] {
				source.draft.Base[path] = versions[group]
			}
		}
		h.leaveOutEmpty(&source.draft, snapshot.Files)
	}
	origin := h.owner.Provider + " account " + h.owner.Account
	if h.owner.ACP {
		origin = h.owner.Provider + " editor sessions (all accounts)"
	}
	id, err := json.Marshal([]any{h.owner, source.id, h.dir, h.kind, snapshot.Files})
	if err != nil {
		return r, err
	}
	key := h.kind + "-" + personalHash(id, true)
	for _, path := range slices.Sorted(maps.Keys(source.draft.Base)) {
		old, exists := snapshot.Files[path]
		data, present := source.draft.Files[path]
		change := HostFileChange{Box: key, Path: filepath.Join(h.sub, path), Origin: origin,
			Trigger: "Personal " + h.kind + " for " + origin + " in this project", Operation: "modify",
			BaseSHA256: personalHash(old.Data, exists), CandidateSHA256: personalHash(data.Data, present)}
		if exists {
			change.BaseMode = old.mode()
		} else {
			change.Operation = "create"
		}
		if present {
			change.Mode = data.mode()
			if exists && bytes.Equal(data.Data, old.Data) && old.Executable != data.Executable {
				change.Operation = "mode"
			}
		} else {
			change.Operation = "delete"
		}
		if source.draft.Base[path] != versions[h.group(path)] {
			change.Conflict = "another version was accepted after this box started"
		}
		if h.kind == "plugins" {
			change.Trigger = "Claude can load commands, tools and hooks from these plugins."
			if present {
				loose := source.id == ""
				location := h.pluginPath(data)
				if loose {
					location = filepath.Join(h.dir, "home", "plugins")
				}
				files, err := h.checkedPlugins(data, loose)
				if err != nil {
					change.Refused = "The plugin folder changed. Save it again and review the new version."
				} else {
					change.Location = location
					change.Diff = append(change.Diff, HostFileDiffRow{Kind: "note", Text: fmt.Sprintf("%d files in this folder", len(files))})
				}
			}
		} else if !h.privateSettings() {
			change.Diff, change.Refused = hostFileDiff(old.Data, data.Data, &change)
		} else {
			// Settings may include bearer tokens, inline credentials or command
			// arguments. Never include raw values in JSON, the terminal or the app.
			change.Trigger = "Future sessions can start commands and MCP servers from this file."
			if present {
				provider, _ := agents.Get(h.owner.Provider)
				a := provider.(agents.ReviewedSettings)
				location := filepath.Join(h.dir, change.Path)
				if source.id != "" {
					rel := source.id + ".raw"
					if h.sub != "home" {
						if !filepath.IsLocal(path) || filepath.Clean(path) != path {
							return r, ErrHostFilesChanged
						}
						rel = filepath.Join(rel, path)
					} else if path != a.SettingsFile() {
						return r, ErrHostFilesChanged
					}
					location = filepath.Join(h.dir, rel)
					dir, err := safefile.OpenRoot(h.dir)
					if err != nil {
						return r, err
					}
					raw, err := safefile.ReadRegular(dir, rel, 4<<20)
					dir.Close()
					if err != nil || !bytes.Equal(raw, data.Data) {
						change.Refused = "The private review copy changed. Dismiss this draft and save the settings again."
						r.Changes = append(r.Changes, change)
						continue
					}
				}
				notes := settingsHold(data.Data)
				var err error
				if h.kind == "preferences" {
					notes = []string{"Personal session preferences"}
					_, err = provider.(agents.ConversationSettings).ConversationPreferences(data.Data, Workdir(h.cfg, h.owner.Project))
				} else if path == filepath.Base(a.SettingsFile()) {
					notes, err = a.SettingsChanges(old.Data, data.Data)
				}
				if err != nil {
					change.Refused = "The settings file could not be parsed. Fix the file and review it again."
				} else {
					change.Location = location
					for _, note := range notes {
						change.Diff = append(change.Diff, HostFileDiffRow{Kind: "note", Text: note})
					}
				}
			}
		}
		r.Changes = append(r.Changes, change)
	}
	if h.grouped() {
		blocked := map[string]bool{}
		for _, c := range r.Changes {
			if !c.Applicable() {
				blocked[h.group(strings.TrimPrefix(c.Path, h.sub+"/"))] = true
			}
		}
		for i, c := range r.Changes {
			if c.Applicable() && blocked[h.group(strings.TrimPrefix(c.Path, h.sub+"/"))] {
				r.Changes[i].Conflict = "another file in this skill could not be applied"
				if h.kind == "hooks" {
					r.Changes[i].Conflict = "another file in this hooks folder could not be applied"
				} else if h.nestedSettings() {
					r.Changes[i].Conflict = "another file in this configuration folder could not be applied"
				}
			}
		}
	}
	if r.Pending() {
		r.personal = source
	}
	return r, nil
}

// ReviewApprovalGroups is every review of files that waits for repo: the changes to the checkout,
// then each agent's own settings, plugins and other files. Each group is a transaction of its own,
// with its own digest, and a person sees them all at once.
func ReviewApprovalGroups(cfg *config.Config, repo string) ([]HostFilesReview, error) {
	normal, err := ReviewHostFiles(repo)
	if err != nil {
		return nil, err
	}
	var groups []HostFilesReview
	if cfg != nil && cfg.ConfigDir != "" {
		groups, err = reviewPersonalFiles(cfg, normal.Repo)
	}
	rebases, rebaseErr := rebaseGroups(normal.Repo)
	setup, setupErr := setupGroups(normal.Repo)
	local, localErr := localGroups(normal.Repo)
	groups = append(append(append(groups, rebases...), setup...), local...)
	sessions, sessionErr := sessionGroups(cfg, normal.Repo)
	groups = append(groups, sessions...)
	err = errors.Join(err, rebaseErr, setupErr, localErr, sessionErr)
	if normal.Pending() {
		if normal.Waiting() && len(normal.Applicable()) == 0 {
			// Nothing in it can be answered yet, so what can be comes first.
			groups = append(groups, normal)
		} else {
			groups = append([]HostFilesReview{normal}, groups...)
		}
	}
	// A folder co:op cannot read never holds up the others. Its error shows once they are answered.
	if len(groups) != 0 {
		return groups, nil
	}
	return nil, err
}

// FindApprovalGroup is the waiting review digest names, and false when none has it.
func FindApprovalGroup(groups []HostFilesReview, digest string) (HostFilesReview, bool) {
	i := slices.IndexFunc(groups, func(r HostFilesReview) bool { return r.Digest() == digest })
	if i < 0 {
		return HostFilesReview{}, false
	}
	return groups[i], true
}

// PendingApprovalFilePaths is the files of every waiting group, without the full checkout diffs.
func PendingApprovalFilePaths(cfg *config.Config, repo string) ([]string, error) {
	paths, err := PendingHostFilePaths(repo)
	if err != nil {
		return paths, err
	}
	groups, err := setupGroups(hostFilesProject(repo))
	if cfg != nil && cfg.ConfigDir != "" {
		personal, personalErr := reviewPersonalFiles(cfg, hostFilesProject(repo))
		groups = append(groups, personal...)
		err = errors.Join(err, personalErr)
	}
	rebases, rebaseErr := rebaseGroups(hostFilesProject(repo))
	local, localErr := localGroups(hostFilesProject(repo))
	err = errors.Join(err, rebaseErr, localErr)
	for _, group := range append(append(groups, rebases...), local...) {
		for _, change := range group.Changes {
			paths = append(paths, change.Path)
		}
	}
	if len(paths) != 0 {
		return paths, nil
	}
	return nil, err
}

func reviewPersonalFiles(cfg *config.Config, repo string) ([]HostFilesReview, error) {
	d, err := resolveHistory(repo)
	if err != nil {
		return nil, err
	}
	var groups []HostFilesReview
	for _, provider := range agents.Names() {
		homes := []personalFolder{personalRoleFolder(cfg, d, provider, "", true)}
		accounts, err := os.ReadDir(filepath.Join(cfg.ConfigDir, provider, "native-homes"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return groups, err
		}
		for _, entry := range accounts {
			if entry.IsDir() && accountNameValid(entry.Name()) {
				homes = append(homes, personalRoleFolder(cfg, d, provider, entry.Name(), false))
			}
		}
		for _, h := range homes {
			var owner nativeHomeOwner
			found, err := config.ReadRecord(filepath.Join(h.dir, "owner.json"), &owner)
			if err != nil {
				return groups, err
			}
			if !found || owner != h.owner {
				continue
			}
			folders := h.folders()
			a, _ := agents.Get(provider)
			if _, ok := a.(agents.ReviewedSettings); ok {
				folders = append(folders, h.settings())
				if state, ok := a.(agents.ConversationSettings); ok {
					folders = append(folders, h.preferences(state))
				}
				if _, ok := a.(agents.HistorySidecars); ok {
					folders = append(folders, h.plugins())
				}
			}
			for _, folder := range folders {
				files, err := folder.read()
				if err != nil {
					return groups, err
				}
				group, err := folder.review(repo, files)
				if err != nil {
					return groups, err
				}
				if group.Pending() {
					groups = append(groups, group)
				}
			}
		}
	}
	return groups, nil
}

func (r HostFilesReview) PersonalKind() string {
	if r.personal == nil {
		return ""
	}
	if r.personal.home.privateSettings() {
		return "settings"
	}
	return r.personal.home.kind
}

func (r HostFilesReview) answerPersonalFiles(ctx context.Context, yes bool) (HostFilesResult, error) {
	h := r.personal.home
	var result HostFilesResult
	err := h.update(ctx, func(root *accountAuthorityRoot, snapshot personalSnapshot) error {
		d, err := resolveHistory(r.Repo)
		if err != nil {
			return err
		}
		if d.owner(h.owner.Provider, h.owner.Account, h.owner.ACP) != h.owner {
			return ErrHostFilesChanged
		}
		current, err := h.review(r.Repo, snapshot)
		if err != nil {
			return err
		}
		if !current.Pending() || current.Digest() != r.Digest() {
			return ErrHostFilesChanged
		}
		proposal := current.personal
		for _, c := range current.Changes {
			if c.Path == h.sub && c.Refused != "" {
				snapshot.Seen["."] = c.CandidateSHA256
				continue
			}
			path := strings.TrimPrefix(c.Path, h.sub+"/")
			data, present := proposal.draft.Files[path]
			if proposal.id == "" {
				group := h.group(path)
				if version, ok := proposal.seen[group]; ok {
					snapshot.Seen[group] = version
				} else {
					delete(snapshot.Seen, group)
				}
			}
			if !yes || !c.Applicable() {
				continue
			}
			if present {
				if h.kind == "plugins" && proposal.id == "" {
					files, err := h.checkedPlugins(data, true)
					if err != nil {
						return err
					}
					if err := h.storePlugins(files, data); err != nil {
						return err
					}
				}
				snapshot.Files[path] = data
			} else {
				delete(snapshot.Files, path)
			}
			result.Published = append(result.Published, c.Path)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// A crash after committing the last answer can leave its draft in
		// place. Finish that rename before replacing the recovery marker.
		if snapshot.LastDraft != "" {
			if err := h.retireDraft(root.path, snapshot.LastDraft); err != nil {
				return err
			}
		}
		if yes && h.kind != "plugins" && (h.kind != "settings" || h.nestedSettings()) {
			if err := h.validatePersonalFiles(root.path, snapshot.Files); err != nil {
				return err
			}
		}
		snapshot.LastDraft = proposal.id
		body, err := json.Marshal(snapshot)
		if err != nil {
			return err
		}
		if err := writeAccountPrivate(root, h.approvedFile(), body); err != nil {
			return err
		}
		if proposal.id != "" {
			// The atomic answer above is authoritative even if archival needs a retry.
			kept := filepath.Join(root.path, "kept-"+proposal.id)
			if err := h.retireDraft(root.path, proposal.id); err != nil {
				kept = filepath.Join(root.path, proposal.id)
			}
			if len(result.Published) != len(current.Changes) {
				result.Kept = append(result.Kept, kept)
			}
		}
		return nil
	})
	if err != nil {
		return HostFilesResult{}, err
	}
	return result, nil
}

func (h personalFolder) retireDraft(dir, id string) error {
	if !accountNameValid(id) || !strings.HasPrefix(id, h.draftPrefix()) {
		return errors.New("invalid personal draft name")
	}
	archive := func(name string) error {
		err := os.Rename(filepath.Join(dir, name), filepath.Join(dir, "kept-"+name))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := archive(id); err != nil {
		return err
	}
	if h.privateSettings() {
		return archive(id + ".raw")
	}
	return nil
}

// Independent drafts can together exceed the listing limit or put a file
// where another one needs a directory. Check the merged names on this disk.
func (h personalFolder) validatePersonalFiles(parent string, files map[string]personalFile) error {
	dir, err := os.MkdirTemp(parent, "check-snapshot-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := seedPersonalFiles(dir, files); err != nil {
		return err
	}
	root, err := safefile.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	_, err = h.readPersonalFiles(root)
	return err
}

func personalNames(files map[string]personalFile) []string { return slices.Sorted(maps.Keys(files)) }

func selectNativeSettings(cfg *config.Config, spec RunSpec, name string, provider agents.ReviewedSettings, shared bool) (*config.Config, personalSnapshot, error) {
	h, err := selectedPersonalFolder(cfg, spec, name)
	if err != nil {
		return nil, personalSnapshot{}, err
	}
	snapshot, err := h.settings().read()
	if err != nil {
		return nil, personalSnapshot{}, err
	}
	path := provider.SettingsFile()
	parent := filepath.Dir(path)
	if parent != "." {
		if !accountNameValid(parent) || !accountNameValid(filepath.Base(path)) || filepath.Dir(h.sub) != parent {
			return nil, personalSnapshot{}, errors.New("invalid nested provider settings")
		}
		return cfg.WithNativeSettings(name, string(snapshot.Files[filepath.Base(path)].Data)), snapshot, nil
	}
	// Preserve the adapter's diagnostics on upgrade. Once the owner has
	// decided, a broken proposal cannot take the previous settings offline.
	if len(snapshot.Seen) == 0 && len(snapshot.Files) == 0 {
		validator, ok := provider.(agents.RootSettings)
		if !ok {
			return nil, personalSnapshot{}, errors.New("missing provider settings validator")
		}
		if err := validator.ValidateSettings(filepath.Join(h.dir, "home", path), shared); err != nil {
			return nil, personalSnapshot{}, err
		}
	} else if err := checkNativeFileTarget(cfg, name, path, "settings"); err != nil {
		return nil, personalSnapshot{}, err
	}
	return cfg.WithNativeSettings(name, string(snapshot.Files[path].Data)), snapshot, nil
}

func selectedPersonalFolder(cfg *config.Config, spec RunSpec, name string) (personalFolder, error) {
	d, err := resolveHistory(spec.executionWorkspace())
	if err != nil {
		return personalFolder{}, err
	}
	h := personalRoleFolder(cfg, d, name, cfg.ActiveProfile(name), spec.ShareACPSessions && name == runPrimary(spec))
	home, err := cfg.NativeHome(name)
	if err != nil {
		return personalFolder{}, err
	}
	if home != filepath.Join(h.dir, "home") || !filepath.IsLocal(h.sub) || h.sub == "." {
		return personalFolder{}, errors.New("personal folder does not match the selected home")
	}
	for _, folder := range h.folders() {
		// Skills and hooks may be supplied by the project's fallback. The mount
		// builder checks them once it knows which source won.
		if !folder.hasFallback() {
			if err := folder.checkTarget(); err != nil {
				return personalFolder{}, err
			}
		}
	}
	return h, nil
}
func (h personalFolder) hasFallback() bool { return h.kind == "skills" || h.kind == "hooks" }

func (h personalFolder) checkTarget() error {
	home := filepath.Join(h.dir, "home")
	root, err := safefile.OpenRoot(home)
	if err != nil {
		return err
	}
	defer root.Close()
	dir, err := safefile.OpenDir(root, h.sub)
	if err == nil {
		dir.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("personal %s need a directory at %s: %w", h.kind, filepath.Join(home, h.sub), err)
	}
	return nil
}

func seedPersonalFiles(dir string, files map[string]personalFile) error {
	for _, path := range personalNames(files) {
		if !filepath.IsLocal(path) || filepath.Clean(path) != path || path == "." {
			return errors.New("invalid personal file path")
		}
		target := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return err
		}
		f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, files[path].mode())
		if err != nil {
			return err
		}
		_, err = f.Write(files[path].Data)
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	return nil
}

// The run removes individual temporary directories and then their parent.
// Neither cleanup may remove the only copy of an unsaved edit.
func (h personalFolder) finish(before personalSnapshot, dir string, retain *bool) error {
	return h.cleanupPersonal(dir, retain, h.save(context.Background(), before, dir))
}

func (h personalFolder) cleanupPersonal(dir string, retain *bool, err error) error {
	if err == nil {
		return runfiles.RemoveAfterUnmount(context.Background(), func() error { return os.RemoveAll(dir) })
	}
	kept, moveErr := h.recover(dir)
	if moveErr != nil {
		kept = dir
		*retain = true
		moveErr = fmt.Errorf("%w. After cleanup look for personal-recovery-%s in the private run or network folder", moveErr, filepath.Base(dir))
	}
	return fmt.Errorf("save changes to personal %s for %s: %w. Check the saved files at %s", h.kind, h.owner.Provider, errors.Join(err, moveErr), kept)
}

// A failed scan must not discard the only edited copy. Move the whole tree
// outside the launch's cleanup scope without traversing any of its entries.
func (h personalFolder) recover(dir string) (string, error) {
	id := "personal-recovery-" + randid.Hex(8)
	dest := filepath.Join(h.dir, id)
	if err := os.Rename(dir, dest); err == nil {
		return dest, nil
	}
	// Runfiles may be on a different device from the account.
	state, err := config.StateHome()
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(state) {
		return "", errors.New("recovery requires an absolute state path")
	}
	parent := filepath.Join(state, "coop", "personal-recovery")
	if err := config.EnsurePrivateDir(parent); err != nil {
		return "", err
	}
	dest = filepath.Join(parent, id)
	return dest, os.Rename(dir, dest)
}
