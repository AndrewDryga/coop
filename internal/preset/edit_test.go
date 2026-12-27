package preset

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
)

func target(t *testing.T, text string) agents.Target {
	t.Helper()
	out, err := agents.ParseTarget(text)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func editOf(p *Preset) (RoleEdit, []RoleEdit) {
	roles := []RoleEdit{}
	for _, r := range p.Roles {
		roles = append(roles, RoleEdit{Name: r.Name, Mode: r.Mode, Targets: slices.Clone(r.Targets), When: slices.Clone(r.When), Prompt: r.PromptText})
	}
	return RoleEdit{Targets: slices.Clone(p.LeadTargets), Prompt: p.LeadPromptText}, roles
}

// changed lists the lines only the old text has and only the new one.
func changed(before, after string) (gone, added []string) {
	a, b := strings.Split(before, "\n"), strings.Split(after, "\n")
	count := map[string]int{}
	for _, l := range a {
		count[l]++
	}
	for _, l := range b {
		if count[l]--; count[l] < 0 {
			added = append(added, l)
		}
	}
	for _, l := range a {
		if count[l] > 0 {
			gone, count[l] = append(gone, l), count[l]-1
		}
	}
	return gone, added
}

func scaffolded(t *testing.T) (Home, string) {
	t.Helper()
	repo := t.TempDir()
	path, err := Scaffold(repo, "team")
	if err != nil {
		t.Fatal(err)
	}
	return Home{Repo: repo}, path
}

func TestSaveChangesOnlyTheEditedLines(t *testing.T) {
	for _, c := range []struct {
		name        string
		edit        func(lead *RoleEdit, roles *[]RoleEdit)
		gone, added []string
	}{
		{"nothing", func(*RoleEdit, *[]RoleEdit) {}, nil, nil},
		{"lead agent stays a list", func(l *RoleEdit, _ *[]RoleEdit) { l.Targets = []agents.Target{target(t, "claude@work,home")} },
			[]string{"  agent: [claude:claude-opus-5-6/xhigh, codex:gpt-6-astra/xhigh]"}, []string{`  agent: ["claude@work,home"]`}},
		{"role agent", func(_ *RoleEdit, r *[]RoleEdit) {
			(*r)[1].Targets = []agents.Target{target(t, "codex"), target(t, "claude/high")}
		}, []string{"    agent: codex:gpt-6-astra/xhigh"}, []string{"    agent: [codex, claude/high]"}},
		{"when", func(_ *RoleEdit, r *[]RoleEdit) { (*r)[0].When = []string{"Bugs: hard ones", "no"} },
			[]string{"    when: [architecture, debugging, code-review, before-commit]"}, []string{`    when: ["Bugs: hard ones", no]`}},
		{"no when", func(_ *RoleEdit, r *[]RoleEdit) { (*r)[0].When = nil },
			[]string{"    when: [architecture, debugging, code-review, before-commit]"}, nil},
		{"a delegate that only advises", func(_ *RoleEdit, r *[]RoleEdit) { (*r)[2].Mode = ModeConsult },
			[]string{"    # Delegates edit files. The lead reviews, checks and commits their work.", "    mode: delegate",
				"    # These delegate settings only accept never.", "    commit: never", "    concurrent: never"},
			[]string{"    mode: consult"}},
		{"remove a role", func(_ *RoleEdit, r *[]RoleEdit) { *r = slices.Delete(*r, 1, 2) },
			[]string{"", "  critic:", "    # Consult roles give read-only advice.", "    mode: consult",
				"    # Use the run's login or a configured server and model, such as lab:coder.", "    # Consult and delegate agents may also be a fallback list.",
				"    agent: codex:gpt-6-astra/xhigh", "    when: [plan-review, security, tradeoffs]", "    prompt: roles/critic.md"}, nil},
		{"add a role", func(_ *RoleEdit, r *[]RoleEdit) {
			*r = append(*r, RoleEdit{Name: "tests", Mode: ModeDelegate, Targets: []agents.Target{target(t, "codex")}, When: []string{"tests"}, Prompt: "Write tests."})
		}, nil, []string{"", "  tests:", "    mode: delegate", "    agent: codex", "    when: [tests]", "    prompt: roles/tests.md"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			home, path := scaffolded(t)
			before, _ := os.ReadFile(path)
			p, digest, err := home.Read("team")
			if err != nil {
				t.Fatal(err)
			}
			lead, roles := editOf(p)
			c.edit(&lead, &roles)
			if err := home.Save("team", digest, lead, roles); err != nil {
				t.Fatal(err)
			}
			after, _ := os.ReadFile(path)
			gone, added := changed(string(before), string(after))
			slices.Sort(gone)
			slices.Sort(added)
			slices.Sort(c.gone)
			slices.Sort(c.added)
			if !slices.Equal(gone, c.gone) || !slices.Equal(added, c.added) {
				t.Fatalf("gone %q\nadded %q\n%s", gone, added, after)
			}
			got, _, err := home.Read("team")
			if err != nil {
				t.Fatal(err)
			}
			gotLead, gotRoles := editOf(got)
			if gotLead.Prompt != lead.Prompt || len(gotRoles) != len(roles) || !slices.Equal(texts(gotLead.Targets), texts(lead.Targets)) {
				t.Fatalf("read back %+v %+v", gotLead, gotRoles)
			}
		})
	}
}

func TestSaveEveryRoleAwayAndBack(t *testing.T) {
	home, _ := scaffolded(t)
	p, digest, _ := home.Read("team")
	lead, roles := editOf(p)
	if err := home.Save("team", digest, lead, nil); err != nil {
		t.Fatal(err)
	}
	p, digest, err := home.Read("team")
	if err != nil || len(p.Roles) != 0 {
		t.Fatalf("%+v %v", p, err)
	}
	// The old prompt files are still there: a role that comes back never writes over one.
	if err := home.Save("team", digest, lead, roles); err != nil {
		t.Fatal(err)
	}
	p, _, err = home.Read("team")
	if err != nil || len(p.Roles) != 3 || p.Roles[0].PromptPath != "roles/thinker-2.md" || p.Roles[0].PromptText != roles[0].Prompt {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestSaveGivesASharedPromptItsOwnFile(t *testing.T) {
	home, path := scaffolded(t)
	data, _ := os.ReadFile(path)
	if err := os.WriteFile(path, []byte(strings.Replace(string(data), "roles/critic.md", "roles/thinker.md", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(filepath.Dir(path), "roles/critic.md"))
	p, digest, err := home.Read("team")
	if err != nil {
		t.Fatal(err)
	}
	lead, roles := editOf(p)
	thinker := roles[0].Prompt
	roles[1].Prompt = "Only the critic."
	if err := home.Save("team", digest, lead, roles); err != nil {
		t.Fatal(err)
	}
	p, _, err = home.Read("team")
	if err != nil || p.Roles[0].PromptText != thinker || p.Roles[1].PromptText != "Only the critic." {
		t.Fatalf("%+v %v", p, err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode())
	}
}

func TestSaveRefusals(t *testing.T) {
	write := func(t *testing.T, text string) (Home, string, string) {
		home := Home{Global: t.TempDir()}
		path := filepath.Join(home.Global, "team", "preset.yaml")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		_, digest, err := home.Read("team")
		if err != nil {
			t.Fatal(err)
		}
		return home, path, digest
	}
	for name, text := range map[string]string{
		"flow lead":  "lead: {agent: claude}\n",
		"flow roles": "lead:\n  agent: claude\nroles: {a: {mode: consult, agent: codex}}\n",
		"crlf":       "lead:\r\n  agent: claude\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			home, path, digest := write(t, text)
			lead := RoleEdit{Targets: []agents.Target{target(t, "codex")}}
			roles := []RoleEdit{{Name: "b", Mode: ModeConsult, Targets: []agents.Target{target(t, "codex")}}}
			if err := home.Save("team", digest, lead, roles); !errors.Is(err, ErrLayout) {
				t.Fatalf("got %v", err)
			}
			if after, _ := os.ReadFile(path); string(after) != text {
				t.Fatalf("changed to %q", after)
			}
		})
	}
	home, path, digest := write(t, "lead:\n  agent: claude\n")
	lead := RoleEdit{Targets: []agents.Target{target(t, "claude")}}
	native := []RoleEdit{{Name: "a", Mode: ModeNative, Targets: []agents.Target{target(t, "codex")}}}
	if err := home.Save("team", digest, lead, native); err == nil || !strings.Contains(err.Error(), "native") {
		t.Fatalf("a native role under another agent: %v", err)
	}
	if err := os.WriteFile(path, []byte("lead:\n  agent: codex\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := home.Save("team", digest, lead, nil); !errors.Is(err, ErrChanged) {
		t.Fatalf("a stale edit: %v", err)
	}
	if err := home.Delete("team", digest); !errors.Is(err, ErrChanged) {
		t.Fatalf("a stale delete: %v", err)
	}
}

// A box writes a project's preset folder, so a link it plants must not carry a save elsewhere.
func TestEditsFollowNoLink(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Run("prompt folder", func(t *testing.T) {
		home := Home{Repo: t.TempDir()}
		if err := home.Create("team", target(t, "claude")); err != nil {
			t.Fatal(err)
		}
		_, digest, _ := home.Read("team")
		if err := os.Symlink(outside, filepath.Join(home.Repo, Dir, "team", "roles")); err != nil {
			t.Fatal(err)
		}
		if err := home.Save("team", digest, RoleEdit{Targets: []agents.Target{target(t, "claude")}, Prompt: "x"}, nil); err == nil {
			t.Fatal("wrote through a link")
		}
	})
	t.Run("presets folder", func(t *testing.T) {
		home := Home{Repo: t.TempDir()}
		if err := os.Mkdir(filepath.Join(home.Repo, ".agent"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(home.Repo, Dir)); err != nil {
			t.Fatal(err)
		}
		if err := home.Create("team", target(t, "claude")); err == nil {
			t.Fatal("created through a link")
		}
	})
	t.Run("file", func(t *testing.T) {
		dir, err := os.Open(outside)
		if err != nil {
			t.Fatal(err)
		}
		defer dir.Close()
		if err := os.Symlink("/etc/hosts", filepath.Join(outside, "a.md")); err != nil {
			t.Fatal(err)
		}
		if err := writeIn(dir, "a.md", []byte("x"), false); err == nil {
			t.Fatal("replaced a link")
		}
		_ = os.Remove(filepath.Join(outside, "a.md"))
	})
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

func TestCopyRenameDelete(t *testing.T) {
	home, path := scaffolded(t)
	mine := Home{Global: filepath.Join(t.TempDir(), "presets")}
	_, digest, _ := home.Read("team")
	if err := mine.Copy("quick", home, "team", digest); err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile(filepath.Join(mine.Global, "quick", "preset.yaml"))
	if err != nil || !strings.Contains(string(text), "# Run: coop quick\n# Inspect: coop presets quick\n") {
		t.Fatalf("%v %s", err, text)
	}
	if err := mine.Copy("quick", home, "team", digest); err == nil || !strings.Contains(err.Error(), "already there") {
		t.Fatalf("copied over a preset: %v", err)
	}
	p, own, err := mine.Read("quick")
	if err != nil || len(p.Roles) != 3 || p.Roles[0].PromptText == "" {
		t.Fatalf("%+v %v", p, err)
	}
	if err := mine.Rename("quick", own, "../x"); err == nil {
		t.Fatal("renamed out of the folder")
	}
	if err := mine.Rename("quick", own, "fast"); err != nil {
		t.Fatal(err)
	}
	if got := ListGlobal(mine.Global); !slices.Equal(got, []string{"fast"}) {
		t.Fatalf("have %v", got)
	}
	_, own, err = mine.Read("fast")
	if err != nil {
		t.Fatal(err)
	}
	if err := mine.Delete("fast", own); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(mine.Global); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
	// A file the preset does not name is somebody's: it stays.
	notes := filepath.Join(filepath.Dir(path), "notes.md")
	if err := os.WriteFile(notes, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := home.Delete("team", digest); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(notes); err != nil {
		t.Fatal(err)
	}
	if _, _, err := home.Read("team"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("still there: %v", err)
	}
}

func written(t *testing.T, files map[string]string) (Home, string) {
	t.Helper()
	home := Home{Global: t.TempDir()}
	dir := filepath.Join(home.Global, "team")
	for rel, text := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return home, dir
}

const twoHelpers = "lead:\n  agent: claude\nroles:\n  a:\n    mode: consult\n    agent: codex\n    prompt: roles/a.md\n  b:\n    mode: consult\n    agent: codex\n    prompt: %s\n"

func TestSaveKnowsAFileByAnySpelling(t *testing.T) {
	for _, spelled := range []string{"./roles/a.md", "roles//a.md", "roles/A.md"} {
		t.Run(spelled, func(t *testing.T) {
			home, _ := written(t, map[string]string{"preset.yaml": strings.Replace(twoHelpers, "%s", spelled, 1), "roles/a.md": "Shared.\n"})
			p, digest, err := home.Read("team")
			if err != nil {
				t.Skipf("this spelling is another file here: %v", err)
			}
			lead, roles := editOf(p)
			roles[1].Prompt = "Only b."
			if err := home.Save("team", digest, lead, roles); err != nil {
				t.Fatal(err)
			}
			p, digest, err = home.Read("team")
			if err != nil || p.Roles[0].PromptText != "Shared." || p.Roles[1].PromptText != "Only b." {
				t.Fatalf("%+v %v", p, err)
			}
			if err := home.Copy("other", home, "team", digest); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCopyOfOneFileSpelledTwice(t *testing.T) {
	home, _ := written(t, map[string]string{"preset.yaml": strings.Replace(twoHelpers, "%s", "./roles/a.md", 1), "roles/a.md": "Shared.\n"})
	_, digest, err := home.Read("team")
	if err != nil {
		t.Fatal(err)
	}
	if err := home.Copy("other", home, "team", digest); err != nil {
		t.Fatal(err)
	}
	if p, _, err := home.Read("other"); err != nil || p.Roles[1].PromptText != "Shared." {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestEditsRefuseAPromptThatIsThePresetItself(t *testing.T) {
	for _, spelled := range []string{"preset.yaml", "./preset.yaml"} {
		text := "lead:\n  agent: claude\n  prompt: " + spelled + "\n"
		home, dir := written(t, map[string]string{"preset.yaml": text})
		p, digest, err := home.Read("team")
		if err != nil {
			t.Fatal(err)
		}
		lead, roles := editOf(p)
		lead.Prompt = "Gone."
		for what, err := range map[string]error{"save": home.Save("team", digest, lead, roles), "copy": home.Copy("other", home, "team", digest), "delete": home.Delete("team", digest)} {
			if !errors.Is(err, ErrLayout) {
				t.Errorf("%s of %s: %v", what, spelled, err)
			}
		}
		if after, _ := os.ReadFile(filepath.Join(dir, "preset.yaml")); string(after) != text {
			t.Fatalf("changed to %q", after)
		}
	}
}

func TestAFailedSaveWritesNothing(t *testing.T) {
	files := map[string]string{"preset.yaml": strings.Replace(twoHelpers, "%s", "sub/b.md", 1), "roles/a.md": "A.\n", "sub/b.md": "B.\n"}
	home, dir := written(t, files)
	p, digest, err := home.Read("team")
	if err != nil {
		t.Fatal(err)
	}
	lead, roles := editOf(p)
	roles[0].Prompt, roles[1].Prompt = "New a.", "New b."
	if err := os.Chmod(filepath.Join(dir, "sub"), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "sub"), 0o755) })
	if err := home.Save("team", digest, lead, roles); err == nil {
		t.Skip("this user can write anywhere")
	}
	for rel, text := range files {
		if after, _ := os.ReadFile(filepath.Join(dir, rel)); string(after) != text {
			t.Errorf("%s is now %q", rel, after)
		}
	}
	if left, _ := os.ReadDir(filepath.Join(dir, "roles")); len(left) != 1 {
		t.Errorf("left %v", left)
	}
}

// The last move fails, so the ones before it are taken back.
func TestAFailedMovePutsTheOthersBack(t *testing.T) {
	home, dir := written(t, map[string]string{"preset.yaml": strings.Replace(twoHelpers, "%s", "sub/b.md", 1), "roles/a.md": "A.\n", "sub/b.md": "B.\n"})
	_, digest, err := home.Read("team")
	if err != nil {
		t.Fatal(err)
	}
	o, err := home.openAt("team", digest)
	if err != nil {
		t.Fatal(err)
	}
	defer o.source.dir.Close()
	err = o.replace(map[string][]byte{"roles/a.md": []byte("New."), "roles/c.md": []byte("New."), "sub/b.md": []byte("New.")}, func() error {
		// A folder in the file's place: nothing can move over it.
		b := filepath.Join(dir, "sub/b.md")
		return errors.Join(os.Remove(b), os.MkdirAll(filepath.Join(b, "x"), 0o755))
	})
	if err == nil {
		t.Fatal("the move over a folder worked")
	}
	if a, _ := os.ReadFile(filepath.Join(dir, "roles/a.md")); string(a) != "A.\n" {
		t.Errorf("a.md is %q", a)
	}
	if left, _ := os.ReadDir(filepath.Join(dir, "roles")); len(left) != 1 {
		t.Errorf("left %v", left)
	}
}

func TestSaveKeepsTheCommentsOfOtherItems(t *testing.T) {
	text := "lead:\n  agent:\n    - claude # the usual\n    - codex # when claude is out\n" +
		"roles:\n  a:\n    mode: consult\n    agent: codex\n    when:\n      - plans # before any code\n      - bugs\n"
	home, dir := written(t, map[string]string{"preset.yaml": text})
	p, digest, err := home.Read("team")
	if err != nil {
		t.Fatal(err)
	}
	lead, roles := editOf(p)
	lead.Targets[1] = target(t, "grok")
	roles[0].When[1] = "hard bugs"
	if err := home.Save("team", digest, lead, roles); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "preset.yaml"))
	want := strings.Replace(strings.Replace(text, "- codex #", "- grok #", 1), "- bugs", "- hard bugs", 1)
	if string(after) != want {
		t.Fatalf("got\n%s", after)
	}
}

func TestSaveAHelperTakenOutAndPutBack(t *testing.T) {
	home, _ := written(t, map[string]string{"preset.yaml": strings.Replace(twoHelpers, "%s", "roles/b.md", 1), "roles/a.md": "A.\n", "roles/b.md": "B.\n"})
	p, digest, err := home.Read("team")
	if err != nil {
		t.Fatal(err)
	}
	lead, roles := editOf(p)
	slices.Reverse(roles)
	roles[1].Prompt = "A again."
	if err := home.Save("team", digest, lead, roles); err != nil {
		t.Fatal(err)
	}
	if p, _, err = home.Read("team"); err != nil || p.Roles[0].PromptText != "A again." || p.Roles[1].PromptText != "B." {
		t.Fatalf("%+v %v", p, err)
	}
}
