package box

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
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
			if at == stop || at == "displaced" && stop == "displaced-delete" {
				os.Exit(73)
			}
			return nil
		}
		result, err := hostFileReview(t, repo).Publish(t.Context())
		t.Fatalf("missed %s: %+v, %v", stop, result, err)
	}
	const first = ".claude/hooks/commit-gate.sh"
	const last = ".claude/hooks/second.sh"
	for _, stop := range []string{"prepared", "renamed", "deleted", "recorded", "displaced", "displaced-delete"} {
		t.Run(stop, func(t *testing.T) {
			repo, start := hostFilesFixture(t)
			box := start()
			if stop == "deleted" || stop == "displaced-delete" {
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
				Files  []struct{ Path, Previous, Candidate, HeldPrefix string }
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
			var held string
			if strings.HasPrefix(stop, "displaced") {
				matches, err := filepath.Glob(filepath.Join(repo, record.Files[0].HeldPrefix+"*"))
				if err != nil || len(matches) != 1 {
					t.Fatalf("held files: %v, %v", matches, err)
				}
				held = matches[0]
				if err := os.WriteFile(held, []byte("open editor save"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			again := hostFileReview(t, repo)
			result, err := again.Publish(t.Context())
			if err != nil || hostFileReview(t, repo).Pending() {
				t.Fatalf("retry: %+v, %v", result, err)
			}
			if held != "" {
				if data, err := os.ReadFile(held); err != nil || string(data) != "open editor save" {
					t.Fatalf("lost displaced edit across retry: %q, %v", data, err)
				}
			}
			after, err := os.Stat(filepath.Join(repo, first))
			switch stop {
			case "deleted", "displaced-delete":
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("deletion: %v", err)
				}
			case "renamed", "recorded", "displaced":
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

func TestHostFilesDisplacedEditorSave(t *testing.T) {
	for _, at := range []string{"exchanging", "removing", "fallback"} {
		for _, second := range []string{"none", "save", "delete"} {
			if second == "delete" && at == "removing" {
				continue
			}
			t.Run(at+"/"+second, func(t *testing.T) {
				const rel = "tools/check.sh"
				repo, start := hostFilesFixture(t)
				box := start()
				if at == "removing" {
					if err := os.Remove(filepath.Join(box.Source(), rel)); err != nil {
						t.Fatal(err)
					}
				} else {
					putHostFile(t, box.Source(), rel, "proposal\n", 0755)
				}
				review := hostFileReview(t, repo)
				save := func(body string) {
					putHostFile(t, repo, "save", body, 0644)
					if err := os.Rename(filepath.Join(repo, "save"), filepath.Join(repo, rel)); err != nil {
						t.Fatal(err)
					}
				}
				hostFilePublishStep = func(step string, _ *os.File, name string) error {
					if name == "check.sh" {
						switch {
						case step == at:
							save("first")
						case step == "exchanging" && at == "fallback":
							save("first")
							return syscall.ENOTSUP
						case step == "displaced" && second == "delete":
							if err := os.Remove(filepath.Join(repo, rel)); err != nil {
								t.Fatal(err)
							}
						case step == "displaced" && second == "save":
							save("second")
						}
					}
					return nil
				}
				t.Cleanup(func() { hostFilePublishStep = nil })
				_, err := review.Publish(t.Context())
				if !errors.Is(err, ErrHostFilesChanged) {
					t.Fatalf("expected a conflict: %v", err)
				}
				want := "first"
				if second != "none" {
					want = "second"
					held, globErr := filepath.Glob(filepath.Join(repo, publishDir, hostFileSlotPrefix(rel)+"*"))
					if globErr != nil || len(held) != 1 || !strings.Contains(err.Error(), filepath.Base(held[0])) {
						t.Fatalf("missing recovery path: %v %v %v", err, held, globErr)
					}
					if body, err := os.ReadFile(held[0]); err != nil || string(body) != "first" {
						t.Fatalf("displaced file: %q, %v", body, err)
					}
				} else if _, err := os.Stat(filepath.Join(repo, publishDir)); !os.IsNotExist(err) {
					t.Fatalf("staging remains: %v", err)
				}
				if body, err := os.ReadFile(filepath.Join(repo, rel)); second == "delete" {
					if !os.IsNotExist(err) {
						t.Fatalf("recreated after outside deletion: %q, %v", body, err)
					}
				} else if err != nil || string(body) != want {
					t.Fatalf("live file: %q, %v", body, err)
				}
				if !hostFileReview(t, repo).Pending() {
					t.Fatal("lost proposal")
				}
			})
		}
	}
}

func TestHostFilesEditorSaveWhileRestoring(t *testing.T) {
	const first = ".claude/hooks/commit-gate.sh"
	repo, start := hostFilesFixture(t)
	box := start()
	putHostFile(t, box.Source(), first, "proposal\n", 0755)
	putHostFile(t, box.Source(), ".claude/hooks/second.sh", "second\n", 0755)
	review := hostFileReview(t, repo)
	restoring := false
	hostFilePublishStep = func(step string, _ *os.File, name string) error {
		if step == "renamed" && name == "second.sh" {
			return errors.New("stop")
		}
		if step == "restoring" && name == first {
			restoring = true
		}
		if restoring && step == "exchanging" {
			putHostFile(t, repo, first, "editor\n", 0644)
		}
		return nil
	}
	t.Cleanup(func() { hostFilePublishStep = nil })
	result, err := review.Publish(t.Context())
	if !errors.Is(err, ErrHostFilesConflict) || len(result.NotRestored) != 1 || result.NotRestored[0].Path != first {
		t.Fatalf("rollback: %+v, %v", result, err)
	}
	if body, err := os.ReadFile(filepath.Join(repo, first)); err != nil || string(body) != "editor\n" {
		t.Fatalf("outside edit: %q, %v", body, err)
	}
}

func TestHostFilesRefreshKeepsBothBoxSaves(t *testing.T) {
	repo, start := hostFilesFixture(t)
	box := start()
	const rel = "tools/check.sh"
	putHostFile(t, repo, rel, "owner\n", 0755)
	hostFilePublishStep = func(step string, _ *os.File, name string) error {
		if name == "check.sh" && (step == "exchanging" || step == "displaced") {
			putHostFile(t, box.Source(), rel, step, 0755)
		}
		return nil
	}
	t.Cleanup(func() { hostFilePublishStep = nil })
	_, err := ReviewHostFiles(repo)
	hostFilePublishStep = nil
	dirs, globErr := filepath.Glob(filepath.Join(box.home, "refresh-*"))
	if err == nil || globErr != nil || len(dirs) != 1 || !strings.Contains(err.Error(), dirs[0]) {
		t.Fatalf("missing conflict directory: %v, %v, %v", err, dirs, globErr)
	}
	var record hostFileBackup
	data, err := os.ReadFile(filepath.Join(dirs[0], "manifest.json"))
	if err != nil || json.Unmarshal(data, &record) != nil || record.Box != box.id || record.Path != rel {
		t.Fatalf("refresh manifest: %s, %v", data, err)
	}
	held, err := filepath.Glob(filepath.Join(dirs[0], record.HeldPrefix+"*"))
	if err != nil || len(held) != 1 {
		t.Fatalf("refresh slots: %v, %v", held, err)
	}
	_ = hostFileReview(t, repo)
	for name, want := range map[string]string{held[0]: "exchanging", filepath.Join(repo, rel): "owner\n", filepath.Join(box.Source(), rel): "displaced"} {
		if data, err := os.ReadFile(name); err != nil || string(data) != want {
			t.Fatalf("%s: %q, %v", name, data, err)
		}
	}
}

// Only a reviewed regular file may be removed. Anything else goes back.
func TestRemoveReviewedPutsBackWhatIsNotAFile(t *testing.T) {
	repo := t.TempDir()
	putHostFile(t, repo, "folder/file", "kept", 0644)
	if err := os.Symlink("folder", filepath.Join(repo, "link")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(repo, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	held, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	dir, err := os.Open(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	for _, name := range []string{"folder", "link", "pipe"} {
		before, err := os.Lstat(filepath.Join(repo, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := removeReviewed(held, dir, name, "", 0); !errors.Is(err, ErrHostFilesChanged) {
			t.Fatalf("%s: %v", name, err)
		}
		if after, err := os.Lstat(filepath.Join(repo, name)); err != nil || !os.SameFile(before, after) {
			t.Fatalf("%s did not come back: %v", name, err)
		}
	}
	if left, err := os.ReadDir(held.Name()); err != nil || len(left) != 0 {
		t.Fatalf("left in staging: %v, %v", left, err)
	}
}
