package box

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/skills"
)

func skillDigest(t *testing.T, cfg *config.Config) string {
	t.Helper()
	_, digest, err := ReadSkillLibrary(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

func addSkill(t *testing.T, cfg *config.Config, name string, all bool, projects ...string) {
	t.Helper()
	when := "Use " + name
	if err := SaveSkill(cfg, SkillChange{Digest: skillDigest(t, cfg), New: true, Name: name, When: &when, Body: "Do " + name, All: all, Projects: projects}); err != nil {
		t.Fatal(err)
	}
}

func TestSkillLibraryGivesChosenProjectsTheirSkills(t *testing.T) {
	cfg, a, b := mcpEditConfig(t), secretStoreRepo(t), secretStoreRepo(t)
	addSkill(t, cfg, "release", false, a)
	addSkill(t, cfg, "review", true)
	names := func(spec RunSpec, repo string) []string {
		var out []string
		for name := range librarySkills(cfg, spec, repo).files {
			out = append(out, name)
		}
		slices.Sort(out)
		return out
	}
	spec := func(repo string) RunSpec { return RunSpec{Repo: repo, Homes: true} }
	if got := names(spec(a), a); !slices.Equal(got, []string{"release", "review"}) {
		t.Fatalf("a gets %v", got)
	}
	if got := names(spec(b), b); !slices.Equal(got, []string{"review"}) {
		t.Fatalf("b gets %v", got)
	}
	for _, none := range []RunSpec{{Repo: a}, {Repo: a, Homes: true, Login: true}, {Repo: a, Homes: true, ControllerJob: true}, {Repo: a, Homes: true, FormatCorrection: true}} {
		if got := names(none, a); got != nil {
			t.Fatalf("%+v gets %v", none, got)
		}
	}
	if err := os.WriteFile(skillLibraryPath(cfg), []byte(`{"version":1,"skills":{"x":{"all":true,"projects":[],"files":{"../x":{"data":""}}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := names(spec(a), a); got != nil {
		t.Fatalf("a library co:op cannot read gives %v", got)
	}
}

func TestLibrarySkillsNeverReplaceOnesThatAreThere(t *testing.T) {
	cfg, repo := mcpEditConfig(t), secretStoreRepo(t)
	for _, name := range []string{"mine", "theirs", "new"} {
		addSkill(t, cfg, name, true)
	}
	dir := t.TempDir()
	for _, there := range []string{filepath.Join(dir, "Mine"), filepath.Join(repo, ".claude", "skills", "theirs")} {
		if err := os.MkdirAll(there, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	added := librarySkills(cfg, RunSpec{Repo: repo, Homes: true}, repo).add(dir, "claude")
	if !slices.Equal(added, []string{"new"}) {
		t.Fatalf("added %v", added)
	}
	text, err := os.ReadFile(filepath.Join(dir, "new", "SKILL.md"))
	if err != nil || !strings.Contains(string(text), "Do new") {
		t.Fatalf("copy = %q, %v", text, err)
	}
}

func TestLibrarySkillsReachARepositoryWithALinkedFolder(t *testing.T) {
	cfg, repo := mcpEditConfig(t), secretStoreRepo(t)
	for _, name := range []string{"theirs", "new"} {
		addSkill(t, cfg, name, true)
	}
	for _, dir := range []string{".agent/skills/theirs", ".claude"} {
		if err := os.MkdirAll(filepath.Join(repo, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../.agent/skills", filepath.Join(repo, ".claude", "skills")); err != nil {
		t.Fatal(err)
	}
	if added := librarySkills(cfg, RunSpec{Repo: repo, Homes: true}, repo).add(t.TempDir(), "claude"); !slices.Equal(added, []string{"new"}) {
		t.Fatalf("added %v", added)
	}
}

func TestASkillThatCannotBeCopiedStopsNothing(t *testing.T) {
	text := map[string]skills.File{skills.Main: {Data: []byte("x")}}
	broken := map[string]skills.File{"a": {}, "a/b": {}}
	dir := t.TempDir()
	run := runSkills{files: map[string]skills.Files{"bad": broken, "Good": text, "good": text}}
	if added := run.add(dir, ""); !slices.Equal(added, []string{"Good"}) {
		t.Fatalf("added %v", added)
	}
	if _, err := os.Lstat(filepath.Join(dir, "bad")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a part of the skill stayed: %v", err)
	}
}

func TestRemoveSkillCopyTakesLockedFolders(t *testing.T) {
	outside := t.TempDir()
	dir := filepath.Join(t.TempDir(), "copy")
	locked := filepath.Join(dir, "locked")
	if err := os.MkdirAll(filepath.Join(locked, "in"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(locked, "out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	if err := removeSkillCopy(dir); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0o500 {
		t.Fatalf("a linked folder changed: %v, %v", info, err)
	}
}

func TestSaveSkill(t *testing.T) {
	cfg, repo := mcpEditConfig(t), secretStoreRepo(t)
	addSkill(t, cfg, "release", false, repo)
	old := skillDigest(t, cfg)
	script := filepath.Join(t.TempDir(), "tag.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := SaveSkill(cfg, SkillChange{Digest: old, Name: "release", Add: []string{script}, All: true}); err != nil {
		t.Fatal(err)
	}
	library, digest, err := ReadSkillLibrary(cfg)
	skill := library["release"]
	if err != nil || !skill.All || len(skill.Projects) != 0 || !skill.Files["tag.sh"].Executable || !strings.Contains(string(skill.Files["SKILL.md"].Data), "Use release") {
		t.Fatalf("saved %+v, %v", skill, err)
	}
	when := "x"
	for what, change := range map[string]SkillChange{
		"an old form":    {Digest: old, Name: "release", All: true},
		"a taken name":   {Digest: digest, New: true, Name: "Release", When: &when, Body: "x", All: true},
		"a bad name":     {Digest: digest, New: true, Name: "../x", When: &when, Body: "x", All: true},
		"no SKILL.md":    {Digest: digest, Name: "release", Remove: []string{"SKILL.md"}, All: true},
		"a missing file": {Digest: digest, Name: "release", Add: []string{script + "x"}, All: true},
		"no project":     {Digest: digest, Name: "release", Projects: []string{"/nowhere/at/all"}},
	} {
		if err := SaveSkill(cfg, change); err == nil {
			t.Errorf("saved %s", what)
		}
	}
	if err := SaveSkill(cfg, SkillChange{Digest: digest, Name: "release", Remove: []string{"tag.sh"}, Projects: []string{repo}}); err != nil {
		t.Fatal(err)
	}
	if library, _, _ := ReadSkillLibrary(cfg); len(library["release"].Files) != 1 || library["release"].All {
		t.Fatalf("saved %+v", library["release"])
	}
	if info, err := os.Stat(skillLibraryPath(cfg)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the library is %v, %v", info, err)
	}
	if err := DeleteSkill(cfg, "release", digest); !errors.Is(err, ErrSkillsChanged) {
		t.Fatalf("deleted from an old form: %v", err)
	}
	if err := DeleteSkill(cfg, "release", skillDigest(t, cfg)); err != nil {
		t.Fatal(err)
	}
}

type skillWeb struct{ body *string }

func (w skillWeb) RoundTrip(r *http.Request) (*http.Response, error) {
	var out bytes.Buffer
	if r.URL.Host == "api.github.com" {
		out.WriteString(strings.Repeat("a", 40))
	} else {
		zip := gzip.NewWriter(&out)
		archive := tar.NewWriter(zip)
		_ = archive.WriteHeader(&tar.Header{Name: "r-a/lint/SKILL.md", Mode: 0o644, Size: int64(len(*w.body)), Typeflag: tar.TypeReg})
		_, _ = io.WriteString(archive, *w.body)
		_, _ = archive.Close(), zip.Close()
	}
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(&out), Request: r}, nil
}

// An import takes exactly the files the person read, or nothing.
func TestImportSkillsTakesWhatWasShown(t *testing.T) {
	cfg := mcpEditConfig(t)
	body := "---\ndescription: Lint\n---\none"
	skills.Transport = skillWeb{&body}
	t.Cleanup(func() { skills.Transport = nil })
	const address = "https://github.com/acme/r"
	shown, err := skills.Fetch(t.Context(), address)
	if err != nil {
		t.Fatal(err)
	}
	pick := SkillPick{Path: "lint", Name: "lint", Digest: shown.Skills[0].Files.Digest()}
	body = "---\ndescription: Lint\n---\ntwo"
	if err := ImportSkills(t.Context(), cfg, skillDigest(t, cfg), address, shown.Commit, []SkillPick{pick}, true, nil); err == nil {
		t.Fatal("imported files nobody read")
	}
	body = "---\ndescription: Lint\n---\none"
	if err := ImportSkills(t.Context(), cfg, skillDigest(t, cfg), address, shown.Commit, []SkillPick{pick}, true, nil); err != nil {
		t.Fatal(err)
	}
	library, digest, _ := ReadSkillLibrary(cfg)
	if source := library["lint"].Source; source == nil || source.Commit != shown.Commit || source.Digest != pick.Digest {
		t.Fatalf("source = %+v", source)
	}
	if err := ImportSkills(t.Context(), cfg, digest, address, shown.Commit, []SkillPick{pick}, true, nil); err == nil {
		t.Fatal("an import replaced a skill")
	}
	body = "---\ndescription: Lint\n---\ntwo"
	next := skills.Files{skills.Main: {Data: []byte(body)}}.Digest()
	if err := UpdateSkill(t.Context(), cfg, digest, "lint", shown.Commit, pick.Digest); err == nil {
		t.Fatal("updated to files nobody read")
	}
	if err := UpdateSkill(t.Context(), cfg, digest, "lint", shown.Commit, next); err != nil {
		t.Fatal(err)
	}
	if library, _, _ := ReadSkillLibrary(cfg); library["lint"].Files.Digest() != next || !library["lint"].All {
		t.Fatalf("updated = %+v", library["lint"])
	}
}

func TestShareProjectSkill(t *testing.T) {
	cfg, repo := mcpEditConfig(t), secretStoreRepo(t)
	folder := filepath.Join(repo, ".agent", "skills", "style")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"SKILL.md": "---\ndescription: House style\n---\nText", ".env": "KEY=1", "guide.md": "More"} {
		if err := os.WriteFile(filepath.Join(folder, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	list, err := ProjectSkills(repo)
	if err != nil || len(list) != 1 || list[0] != (ProjectSkill{"style", "House style"}) {
		t.Fatalf("listed %v, %v", list, err)
	}
	files, err := ReadProjectSkill(cfg, repo, "style")
	if err != nil || len(files) != 2 {
		t.Fatalf("read %d files, %v", len(files), err)
	}
	if err := ShareProjectSkill(cfg, skillDigest(t, cfg), repo, "style", "other", true, nil); !errors.Is(err, ErrSkillsChanged) {
		t.Fatalf("shared files nobody read: %v", err)
	}
	if err := ShareProjectSkill(cfg, skillDigest(t, cfg), repo, "style", files.Digest(), true, nil); err != nil {
		t.Fatal(err)
	}
	if library, _, _ := ReadSkillLibrary(cfg); library["style"].Files.Digest() != files.Digest() {
		t.Fatalf("shared %+v", library)
	}
}
