package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"slices"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/skills"
)

// The desktop app's Skills table, panel and import. A skill's text is only ever shown or saved here:
// agents read it in their box, and nothing on this computer runs it.

// desktopSkillLimit holds the largest SKILL.md with every letter written as a JSON escape.
const desktopSkillLimit = 8 << 20

// desktopSkill is one row: a skill of the library, or one a project keeps in its own repository.
type desktopSkill struct {
	Name     string   `json:"name"`
	When     string   `json:"when"`
	From     string   `json:"from,omitempty"` // the site it was imported from
	Commit   string   `json:"commit,omitempty"`
	Link     string   `json:"link,omitempty"`
	All      bool     `json:"all"`
	Projects []string `json:"projects"`
	Own      bool     `json:"own,omitempty"` // Projects holds the one whose repository has it
}

type desktopSkillFile struct {
	Path   string `json:"path"`
	Script bool   `json:"script"`
	Text   string `json:"text"`             // empty when it is no text
	Plain  bool   `json:"plain"`            // Text is all of it
	Hidden bool   `json:"hidden,omitempty"` // it has characters a person cannot see
}

// desktopSkillText is a whole skill as a person reads it.
type desktopSkillText struct {
	Path   string             `json:"path,omitempty"` // its folder at the address
	Name   string             `json:"name"`
	When   string             `json:"when"`
	Body   string             `json:"body"`
	Text   string             `json:"text"` // SKILL.md as it is, its settings included
	Files  []desktopSkillFile `json:"files"`
	Digest string             `json:"digest"`
	Edited bool               `json:"edited,omitempty"` // changed here since it was imported
	Hidden bool               `json:"hidden,omitempty"` // Text has characters a person cannot see
	Error  string             `json:"error,omitempty"`
}

type desktopSkillAnswer struct {
	Commit string             `json:"commit,omitempty"`
	Skills []desktopSkillText `json:"skills"`
	Error  string             `json:"error,omitempty"`
}

type desktopSkillForm struct {
	Digest   string          `json:"digest"`
	New      bool            `json:"new"`
	Name     string          `json:"name"`
	When     *string         `json:"when"`
	Body     string          `json:"body"`
	Add      []string        `json:"add"`
	Remove   []string        `json:"remove"`
	All      bool            `json:"all"`
	Projects []string        `json:"projects"`
	Address  string          `json:"address"`
	Commit   string          `json:"commit"`
	Picks    []box.SkillPick `json:"picks"`
	Folder   string          `json:"folder"` // the project whose own skill this is
	Shown    string          `json:"shown"`  // the digest of the files the person was shown
}

func (a *app) desktopSkills(projects []desktopLoadoutProject) ([]desktopSkill, string, error) {
	out := []desktopSkill{}
	library, digest, err := box.ReadSkillLibrary(a.cfg)
	for _, name := range slices.Sorted(maps.Keys(library)) {
		skill := library[name]
		row := desktopSkill{Name: name, All: skill.All, Projects: append([]string{}, skill.Projects...)}
		row.When, _, _ = skill.Files.Text()
		if source := skill.Source; source != nil {
			row.From, row.Commit = skills.Site(source.Address), source.Commit
			row.Link = skills.Link(source.Address, source.Commit, source.Path)
		}
		out = append(out, row)
	}
	for _, project := range projects {
		if project.Name == "" {
			continue
		}
		own, _ := box.ProjectSkills(project.Folder) // the page still lists the rest
		for _, skill := range own {
			out = append(out, desktopSkill{Name: skill.Name, When: skill.When, Projects: []string{project.Name}, Own: true})
		}
	}
	return out, digest, err
}

func skillText(folder, name string, files skills.Files) desktopSkillText {
	out := desktopSkillText{Path: folder, Name: name, Text: string(files[skills.Main].Data), Files: []desktopSkillFile{}, Digest: files.Digest(), Hidden: files.Hidden(skills.Main)}
	var err error
	if out.When, out.Body, err = files.Text(); err != nil {
		out.Error = sentence(err.Error())
	}
	for _, inside := range slices.Sorted(maps.Keys(files)) {
		if inside == skills.Main {
			continue
		}
		one := desktopSkillFile{Path: inside, Script: files.Script(inside), Hidden: files.Hidden(inside)}
		if text, plain := files.Plain(inside); plain {
			one.Text, one.Plain = text, true
		}
		out.Files = append(out.Files, one)
	}
	return out
}

func (a *app) cmdDesktopSkills(args []string, stdin io.Reader) (int, error) {
	if len(args) != 1 {
		return 1, errors.New("expected one operation")
	}
	var form desktopSkillForm
	if err := loadoutForm("config", stdin, desktopSkillLimit, &form); err != nil {
		return 2, err
	}
	ctx := context.Background()
	answer := func(commit string, found []desktopSkillText, err error) (int, error) {
		out := desktopSkillAnswer{Commit: commit, Skills: found}
		if out.Skills == nil {
			out.Skills = []desktopSkillText{}
		}
		if err != nil {
			out.Error = sentence(err.Error())
		}
		return 0, json.NewEncoder(os.Stdout).Encode(out)
	}
	saved := func(err error) (int, error) { return loadoutSaved(err, box.ErrSkillsChanged) }
	switch args[0] {
	case "read":
		if form.Folder != "" {
			files, err := box.ReadProjectSkill(a.cfg, form.Folder, form.Name)
			if err != nil {
				return answer("", nil, err)
			}
			return answer("", []desktopSkillText{skillText("", form.Name, files)}, nil)
		}
		library, _, err := box.ReadSkillLibrary(a.cfg)
		skill, some := library[form.Name]
		if err == nil && !some {
			err = errors.New("this skill is gone")
		}
		if err != nil {
			return answer("", nil, err)
		}
		text := skillText("", form.Name, skill.Files)
		text.Edited = skill.Source != nil && skill.Source.Digest != text.Digest
		return answer("", []desktopSkillText{text}, nil)
	case "find":
		fetched, err := skills.Fetch(ctx, form.Address)
		return answer(fetched.Commit, foundSkills(fetched), err)
	case "check":
		library, _, err := box.ReadSkillLibrary(a.cfg)
		if err != nil {
			return answer("", nil, err)
		}
		source := library[form.Name].Source
		if source == nil {
			return answer("", nil, errors.New("this skill was not imported"))
		}
		fetched, err := skills.Fetch(ctx, source.Address)
		if err != nil {
			return answer("", nil, err)
		}
		found := slices.DeleteFunc(foundSkills(fetched), func(s desktopSkillText) bool { return s.Path != source.Path })
		if len(found) == 0 {
			return answer("", nil, errors.New("the skill is no longer at the address it came from"))
		}
		if found[0].Digest == source.Digest {
			found = nil // nothing newer
		}
		return answer(fetched.Commit, found, nil)
	case "save":
		return saved(box.SaveSkill(a.cfg, box.SkillChange{Digest: form.Digest, New: form.New, Name: form.Name, When: form.When, Body: form.Body,
			Add: form.Add, Remove: form.Remove, All: form.All, Projects: form.Projects}))
	case "delete":
		return saved(box.DeleteSkill(a.cfg, form.Name, form.Digest))
	case "import":
		return saved(box.ImportSkills(ctx, a.cfg, form.Digest, form.Address, form.Commit, form.Picks, form.All, form.Projects))
	case "update":
		return saved(box.UpdateSkill(ctx, a.cfg, form.Digest, form.Name, form.Commit, form.Shown))
	case "edit":
		if form.When == nil {
			return saved(errors.New("say when agents should use the skill"))
		}
		return saved(box.EditProjectSkill(a.cfg, form.Folder, form.Name, form.Shown, *form.When, form.Body))
	case "share":
		return saved(box.ShareProjectSkill(a.cfg, form.Digest, form.Folder, form.Name, form.Shown, form.All, form.Projects))
	}
	return 1, errors.New("unknown operation")
}

func foundSkills(fetched skills.Fetched) []desktopSkillText {
	out := []desktopSkillText{}
	for _, found := range fetched.Skills {
		text := skillText(found.Path, found.Name, found.Files)
		if found.Err != nil {
			text.Error = sentence(found.Err.Error())
		}
		out = append(out, text)
	}
	return out
}
