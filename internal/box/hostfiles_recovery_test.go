package box

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func TestHostFilesKeepConcurrentEditToEarlierMember(t *testing.T) {
	repo, start := hostFilesFixture(t)
	box := start()
	const first = ".claude/hooks/commit-gate.sh"
	const last = ".claude/hooks/second.sh"
	putHostFile(t, box.Source(), first, "true\ntrue\n", 0755)
	putHostFile(t, box.Source(), last, "true\n", 0755)
	review := hostFileReview(t, repo)
	hostFilePublishStep = func(at string, _ *os.File, name string) error {
		if at == "renamed" && name == "second.sh" {
			putHostFile(t, repo, first, "editor save\n", 0644)
		}
		return nil
	}
	t.Cleanup(func() { hostFilePublishStep = nil })
	got, err := review.Publish(t.Context())
	if !errors.Is(err, ErrHostFilesConflict) || len(got.NotRestored) != 1 || got.NotRestored[0].Path != first || !slices.Equal(got.Restored, []string{last}) {
		t.Fatalf("group after outside edit = %+v, %v", got, err)
	}
	if body, err := os.ReadFile(filepath.Join(repo, first)); err != nil || string(body) != "editor save\n" {
		t.Fatalf("outside edit: %q, %v", body, err)
	}
	if body, err := os.ReadFile(got.NotRestored[0].Previous); err != nil || string(body) != "true\n" {
		t.Fatalf("backup: %q, %v", body, err)
	}
	if _, err := os.Stat(filepath.Join(repo, last)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("second file: %v", err)
	}
}

func TestHostFilesProcessExit(t *testing.T) {
	if len(os.Args) >= 3 && os.Args[len(os.Args)-3] == "--" {
		repo, stop := os.Args[len(os.Args)-2], os.Args[len(os.Args)-1]
		hostFilePublishStep = func(at string, _ *os.File, _ string) error {
			if at == stop {
				os.Exit(73)
			}
			return nil
		}
		result, err := hostFileReview(t, repo).Publish(t.Context())
		t.Fatalf("missed %s: %+v, %v", stop, result, err)
	}
	const first = ".claude/hooks/commit-gate.sh"
	const last = ".claude/hooks/second.sh"
	for _, stop := range []string{"prepared", "renamed", "deleted", "recorded"} {
		t.Run(stop, func(t *testing.T) {
			repo, start := hostFilesFixture(t)
			box := start()
			if stop == "deleted" {
				if err := os.Remove(filepath.Join(box.Source(), first)); err != nil {
					t.Fatal(err)
				}
			} else {
				putHostFile(t, box.Source(), first, "true\ntrue\n", 0755)
			}
			putHostFile(t, box.Source(), last, "true\n", 0755)
			before := hostFileReview(t, repo)
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHostFilesProcessExit$", "--", repo, stop)
			out, err := cmd.CombinedOutput()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 73 {
				t.Fatalf("child: %v: %s", err, out)
			}
			paths, err := filepath.Glob(filepath.Join(box.home, "review-*", "manifest.json"))
			if err != nil || len(paths) != 1 {
				t.Fatalf("recovery record: %v, %v", paths, err)
			}
			data, err := os.ReadFile(paths[0])
			var record struct {
				Digest string
				Files  []struct{ Path, Previous, Candidate string }
			}
			if err != nil || json.Unmarshal(data, &record) != nil || record.Digest != before.Digest() || len(record.Files) != 2 || record.Files[0].Path != first || record.Files[1].Path != last {
				t.Fatalf("recovery record: %q, %v", data, err)
			}
			stage := filepath.Dir(paths[0])
			for name, want := range map[string]string{record.Files[0].Previous: "true\n", record.Files[1].Candidate: "true\n"} {
				if body, err := os.ReadFile(filepath.Join(stage, name)); err != nil || string(body) != want {
					t.Fatalf("saved %q: %q, %v", name, body, err)
				}
			}
			old, _ := os.Stat(filepath.Join(repo, first))
			again := hostFileReview(t, repo)
			result, err := again.Publish(t.Context())
			if err != nil || hostFileReview(t, repo).Pending() {
				t.Fatalf("retry: %+v, %v", result, err)
			}
			after, err := os.Stat(filepath.Join(repo, first))
			switch stop {
			case "deleted":
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("deletion: %v", err)
				}
			case "renamed", "recorded":
				if err != nil || old == nil || !os.SameFile(old, after) {
					t.Fatal("first file rewritten")
				}
			}
			if body, err := os.ReadFile(filepath.Join(repo, last)); err != nil || string(body) != "true\n" {
				t.Fatalf("final file: %q, %v", body, err)
			}
		})
	}
}

func TestHostFilesKeepOutsideDeletionAfterRename(t *testing.T) {
	repo, start := hostFilesFixture(t)
	box := start()
	putHostFile(t, box.Source(), ".claude/settings.json", "{}\n", 0644)
	file := filepath.Join(repo, ".claude/settings.json")
	hostFilePublishStep = func(step string, _ *os.File, name string) error {
		if step == "renamed" && name == "settings.json" {
			return os.Remove(file)
		}
		return nil
	}
	t.Cleanup(func() { hostFilePublishStep = nil })
	result, err := hostFileReview(t, repo).Publish(t.Context())
	if !errors.Is(err, ErrHostFilesConflict) || len(result.NotRestored) != 1 || hostFileBody(t, result.NotRestored[0].Previous) != proposalSettings {
		t.Fatalf("lost previous copy: %+v, %v", result, err)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("outside deletion undone: %v", err)
	}
}
