package box

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
)

func TestPersonalRoleDraftsStayBoundToTheirBase(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	repo := t.TempDir()
	if _, err := PrepareNativeHome(t.Context(), cfg, "codex", "work", repo, false); err != nil {
		t.Fatal(err)
	}
	d, err := resolveHistory(repo)
	if err != nil {
		t.Fatal(err)
	}
	h := personalRoleFolder(cfg, d, "codex", "work", false)
	start, err := h.read()
	if err != nil {
		t.Fatal(err)
	}
	edit := func(value string) {
		t.Helper()
		dir := t.TempDir()
		if err := seedPersonalFiles(dir, map[string]personalFile{"helper.toml": {Data: []byte(value)}}); err != nil {
			t.Fatal(err)
		}
		if err := h.save(t.Context(), start, dir); err != nil {
			t.Fatal(err)
		}
	}
	pending := func() HostFilesReview {
		t.Helper()
		r, err := ReviewApprovalFiles(cfg, repo)
		if err != nil || r.PersonalKind() != "roles" || len(r.Changes) != 1 {
			t.Fatalf("role review: %+v, %v", r, err)
		}
		return r
	}
	edit("one")
	edit("two")
	first := pending()
	if _, err := first.Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := first.Publish(t.Context()); !errors.Is(err, ErrHostFilesChanged) {
		t.Fatalf("stale approval: %v", err)
	}
	// Simulate interruption after approval but before archival of the draft.
	id := first.personal.id
	if err := os.Rename(filepath.Join(h.dir, "kept-"+id), filepath.Join(h.dir, id)); err != nil {
		t.Fatal(err)
	}
	second := pending()
	if len(second.Applicable()) != 0 || second.Changes[0].Conflict == "" {
		t.Fatal("stale draft offered for publication")
	}
	if _, err := second.Dismiss(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r, err := ReviewApprovalFiles(cfg, repo); err != nil || r.Pending() {
		t.Fatalf("interrupted approval reappeared: %+v, %v", r, err)
	}
	roles, err := h.read()
	if err != nil || string(roles.Files["helper.toml"].Data) != string(first.personal.draft.Files["helper.toml"].Data) {
		t.Fatalf("lost accepted role: %v", err)
	}
	for _, other := range []personalFolder{personalRoleFolder(cfg, d, "codex", "other", false), personalRoleFolder(cfg, d, "codex", "work", true)} {
		if r, err := other.read(); err != nil || len(r.Files) != 0 {
			t.Fatal("personal roles crossed accounts or editor mode")
		}
	}
}

func TestPersonalRoleDraftRecovery(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	h := personalFolder{dir: root}
	if err := os.WriteFile(filepath.Join(dir, "helper"), []byte("draft"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("helper", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := h.save(t.Context(), personalSnapshot{}, dir); err == nil {
		t.Fatal("incomplete scan saved as an edit")
	}
	kept, err := h.recover(dir)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(kept, "helper")); err != nil || string(b) != "draft" {
		t.Fatal("edited copy missing")
	}
	if err := h.validatePersonalFiles(root, map[string]personalFile{"team": {}, "team/helper": {}}); err == nil {
		t.Fatal("accepted a file and directory with the same name")
	}
}

func TestPersonalRolesIncompleteLegacyListing(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	repo := t.TempDir()
	home, err := PrepareNativeHome(t.Context(), cfg, "claude", "work", repo, false)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "agents")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(dir, "old")); err != nil {
		t.Fatal(err)
	}
	group, err := ReviewApprovalFiles(cfg, repo)
	if err != nil || len(group.Changes) != 1 || len(group.Applicable()) != 0 {
		t.Fatalf("unreadable role folder: %+v %v", group, err)
	}
	if _, err := group.Dismiss(t.Context()); err != nil {
		t.Fatal(err)
	}
	if group, err = ReviewApprovalFiles(cfg, repo); err != nil || group.Pending() {
		t.Fatalf("repeated refusal: %+v %v", group, err)
	}
}

func TestPersonalRoleRecoveryKeepsTheOriginalOnMoveFailure(t *testing.T) {
	dir := t.TempDir()
	h := personalFolder{dir: filepath.Join(t.TempDir(), "missing")}
	t.Setenv("XDG_STATE_HOME", "relative")
	if err := os.Symlink("missing", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	retain := false
	err := h.finish(personalSnapshot{}, dir, &retain)
	if err == nil || !strings.Contains(err.Error(), dir) || !retain {
		t.Fatalf("lost failed copy: %v, retained %t", err, retain)
	}
}

func TestPersonalSkillsAreReviewedTogether(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	repo := t.TempDir()
	home, err := PrepareNativeHome(t.Context(), cfg, "codex", "work", repo, false)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(home, "skills")
	write := func(name, data string, mode os.FileMode) {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(".system/installer/SKILL.md", "bundled", 0600)
	write("verify/SKILL.md", "check", 0600)
	write("verify/helper", "hidden\x00", 0700)
	write("separate/SKILL.md", "other", 0600)
	review := func() HostFilesReview {
		t.Helper()
		r, err := ReviewApprovalFiles(cfg, repo)
		if err != nil || r.PersonalKind() != "skills" {
			t.Fatalf("skills missing: %+v, %v", r, err)
		}
		return r
	}
	first := review()
	if len(first.Changes) != 3 || len(first.Applicable()) != 1 || first.Applicable()[0].Path != "skills/separate/SKILL.md" {
		t.Fatalf("expected only the independent skill: %+v", first.Changes)
	}
	if _, err := first.Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	write("verify/helper", "fixed", 0700)
	second := review()
	if len(second.Applicable()) != 2 {
		t.Fatal("a repaired skill needs its entire definition")
	}
	if _, err := second.Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "verify/helper"), 0600); err != nil {
		t.Fatal(err)
	}
	third := review()
	found := false
	for _, c := range third.Changes {
		if c.Path == "skills/verify/helper" && c.Operation == "mode" && c.Mode == 0600 && c.BaseMode == 0700 {
			found = true
		}
	}
	if !found {
		t.Fatalf("executable change missing: %+v", third.Changes)
	}
	if _, err := third.Dismiss(t.Context()); err != nil {
		t.Fatal(err)
	}
	stored, err := third.personal.home.read()
	if err != nil || !stored.Files["verify/helper"].Executable {
		t.Fatalf("decline changed accepted script: %v", err)
	}
}

func TestPersonalSupportingScriptCannotChangeAnOlderDraft(t *testing.T) {
	for _, tc := range []struct{ provider, kind, first, second string }{
		{"codex", "skills", "verify/SKILL.md", "verify/helper.sh"},
		{"claude", "hooks", "verify.sh", "helper.sh"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
			repo := t.TempDir()
			if _, err := PrepareNativeHome(t.Context(), cfg, tc.provider, "work", repo, false); err != nil {
				t.Fatal(err)
			}
			d, err := resolveHistory(repo)
			if err != nil {
				t.Fatal(err)
			}
			var h personalFolder
			for _, folder := range personalRoleFolder(cfg, d, tc.provider, "work", false).folders() {
				if folder.kind == tc.kind {
					h = folder
					break
				}
			}
			base, err := h.read()
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{tc.first, tc.second} {
				dir := t.TempDir()
				if err := seedPersonalFiles(dir, map[string]personalFile{name: {Data: []byte("edit")}}); err != nil {
					t.Fatal(err)
				}
				if err := h.save(t.Context(), base, dir); err != nil {
					t.Fatal(err)
				}
			}
			first, err := ReviewApprovalFiles(cfg, repo)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := first.Publish(t.Context()); err != nil {
				t.Fatal(err)
			}
			second, err := ReviewApprovalFiles(cfg, repo)
			if err != nil || len(second.Changes) != 1 || len(second.Applicable()) != 0 {
				t.Fatalf("mixed two different folder versions: %+v, %v", second, err)
			}
		})
	}
}

func TestPersonalFilesReadPreviousRoles(t *testing.T) {
	var snapshot personalSnapshot
	var draft personalDraft
	for _, target := range []any{&snapshot, &draft} {
		if err := json.Unmarshal([]byte(`{"Files":{"review.md":"aGVscGVy"}}`), target); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []personalFile{snapshot.Files["review.md"], draft.Files["review.md"]} {
		if string(file.Data) != "helper" || file.Executable {
			t.Fatalf("old role did not survive: %+v", file)
		}
	}
}

func TestPersonalSkillsDoNotInheritOmittedFiles(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	repo := t.TempDir()
	home, err := PrepareNativeHome(t.Context(), cfg, "codex", "work", repo, false)
	if err != nil {
		t.Fatal(err)
	}
	d, err := resolveHistory(repo)
	if err != nil {
		t.Fatal(err)
	}
	h := personalRoleFolder(cfg, d, "codex", "work", false).folders()[1]
	start, err := h.read()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	files := map[string]personalFile{"verify/SKILL.md": {Data: []byte("first")}, "verify/check": {Data: []byte("script"), Executable: true}}
	if err := seedPersonalFiles(dir, files); err != nil {
		t.Fatal(err)
	}
	if err := h.save(t.Context(), start, dir); err != nil {
		t.Fatal(err)
	}
	r, err := ReviewApprovalFiles(cfg, repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	delete(files, "verify/check")
	if err := seedPersonalFiles(filepath.Join(home, "skills"), files); err != nil {
		t.Fatal(err)
	}
	r, err = ReviewApprovalFiles(cfg, repo)
	if err != nil || len(r.Changes) != 1 || r.Changes[0].Path != "skills/verify/check" || r.Changes[0].Operation != "delete" {
		t.Fatalf("missing script removal: %+v, %v", r, err)
	}
}

func TestPersonalSkillsIgnoreBundledFilesBeforeCounting(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".system"), 0700); err != nil {
		t.Fatal(err)
	}
	for i := range maxOwnAgentFiles {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprint(i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	h := personalFolder{owner: nativeHomeOwner{Provider: "codex"}, kind: "skills"}
	if files, err := h.readPersonalFiles(root); err != nil || len(files) != maxOwnAgentFiles {
		t.Fatalf("bundled files counted: %d, %v", len(files), err)
	}
}
