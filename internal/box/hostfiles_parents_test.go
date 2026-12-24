package box

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestHostFilesBindReviewedParents(t *testing.T) {
	const rel = ".claude/hooks/commit-gate.sh"
	for _, step := range []string{"before", "prepared", "staged", "renamed", "restoring", "delete", "root"} {
		t.Run(step, func(t *testing.T) {
			repo, start := hostFilesFixture(t)
			box := start()
			const draft = "true\ntrue\n"
			if step == "delete" {
				if err := os.Remove(filepath.Join(box.Source(), rel)); err != nil {
					t.Fatal(err)
				}
			} else {
				putHostFile(t, box.Source(), rel, draft, 0755)
			}
			review := hostFileReview(t, repo)
			if len(review.Applicable()) != 1 {
				t.Fatalf("review = %v", hostFileOperations(review))
			}
			moved := false
			swap := func() {
				t.Helper()
				old := filepath.Join(repo, ".claude/hooks")
				if step == "root" {
					old = repo
				}
				detached := filepath.Join(t.TempDir(), "old")
				if err := os.Rename(old, detached); err != nil {
					t.Fatal(err)
				}
				moved = true
				body := "true\n"
				if step == "restoring" || step == "renamed" {
					body = draft
				}
				putHostFile(t, repo, rel, body, 0755)
			}
			if step == "before" || step == "root" {
				swap()
			}
			hostFilePublishStep = func(at string, _ *os.File, _ string) error {
				if step == "restoring" && at == "renamed" {
					return ErrHostFilesChanged
				}
				if at == step || at == "prepared" && step == "delete" {
					swap()
				}
				return nil
			}
			t.Cleanup(func() { hostFilePublishStep = nil })
			result, err := review.Publish(t.Context())
			if !moved || !errors.Is(err, ErrHostFilesChanged) || len(result.Published) != 0 {
				t.Fatalf("moved=%v published=%+v err=%v", moved, result, err)
			}
			want := "true\n"
			if step == "renamed" || step == "restoring" {
				want = draft
				if len(result.NotRestored) != 1 || hostFileBody(t, result.NotRestored[0].Previous) != "true\n" {
					t.Fatalf("missing previous version: %+v", result)
				}
			}
			if got := hostFileBody(t, filepath.Join(repo, rel)); got != want {
				t.Fatalf("wrote to replacement folder: %q", got)
			}
		})
	}
}

func TestHostFilesOnlyShareParentsCreatedByThisPublication(t *testing.T) {
	for _, create := range []bool{true, false} {
		t.Run(map[bool]string{true: "outside", false: "siblings"}[create], func(t *testing.T) {
			repo, start := hostFilesFixture(t)
			box := start()
			files := []string{".claude/hooks/new/one.sh", ".claude/hooks/new/two.sh"}
			for _, f := range files {
				putHostFile(t, box.Source(), f, "true\n", 0755)
			}
			review := hostFileReview(t, repo)
			hostFilePublishStep = func(at string, _ *os.File, _ string) error {
				if create && at == "prepared" {
					return os.Mkdir(filepath.Join(repo, ".claude/hooks/new"), 0755)
				}
				return nil
			}
			t.Cleanup(func() { hostFilePublishStep = nil })
			result, err := review.Publish(t.Context())
			if create {
				if !errors.Is(err, ErrHostFilesChanged) || len(result.Published) != 0 || hostFileBody(t, filepath.Join(repo, files[0])) != "absent" {
					t.Fatalf("new folder accepted: %+v %v", result, err)
				}
			} else if err != nil || !slices.Equal(result.Published, files) {
				t.Fatalf("sibling proposals: %+v %v", result, err)
			}
		})
	}
}

func TestHostFilesKeepEquivalentEditorSave(t *testing.T) {
	repo, start := hostFilesFixture(t)
	box := start()
	const rel = ".claude/hooks/commit-gate.sh"
	putHostFile(t, box.Source(), rel, "true\ntrue\n", 0755)
	review := hostFileReview(t, repo)
	putHostFile(t, repo, "save", "true\n", 0755)
	if err := os.Rename(filepath.Join(repo, "save"), filepath.Join(repo, rel)); err != nil {
		t.Fatal(err)
	}
	if result, err := review.Publish(t.Context()); err != nil || !slices.Equal(result.Published, []string{rel}) {
		t.Fatalf("atomic save: %+v %v", result, err)
	}
}

func TestHostFilesRestoreLinkedHookDeletion(t *testing.T) {
	repo := linkedHooksFixture(t)
	box := gitProposals(t, repo)
	for _, name := range []string{"pre-commit", "pre-push"} {
		if err := os.Remove(filepath.Join(box.Source(), "tools/hooks", name)); err != nil {
			t.Fatal(err)
		}
	}
	review := hostFileReview(t, repo)
	hostFilePublishStep = func(at string, _ *os.File, _ string) error {
		if at == "prepared" {
			putHostFile(t, repo, "tools/hooks/pre-push", "true\ntrue\n", 0755)
		}
		return nil
	}
	t.Cleanup(func() { hostFilePublishStep = nil })
	result, err := review.Publish(t.Context())
	if !errors.Is(err, ErrHostFilesChanged) || !slices.Equal(result.Restored, []string{"tools/hooks/pre-commit"}) ||
		hostFileBody(t, filepath.Join(repo, "tools/hooks/pre-commit")) != "true\n" ||
		hostFileBody(t, filepath.Join(repo, "tools/hooks/pre-push")) != "true\ntrue\n" {
		t.Fatalf("rollback: %+v %v", result, err)
	}
}
