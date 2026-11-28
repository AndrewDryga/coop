package forkspace

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func independentAdmissionFixture(t *testing.T) (string, string) {
	t.Helper()
	workspace := t.TempDir()
	lock := filepath.Join(workspace, ".git", "objects", "maintenance.lock")
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return workspace, lock
}

// Remove an actual enumerated entry before Info, then mutate only after that
// partial pass has failed. The next attempt must rediscover the complete tree.
func admissionWalkWithVanishingLock(t *testing.T, lock string, after func()) func(string, fs.WalkDirFunc) error {
	t.Helper()
	return func(root string, visit fs.WalkDirFunc) error {
		return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if path != lock || err != nil {
				return visit(path, entry, err)
			}
			if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}
			err = visit(path, entry, nil)
			if after != nil {
				after()
			}
			return err
		})
	}
}

func TestIndependentGitRestartsAfterEnumeratedEntryDisappears(t *testing.T) {
	workspace, lock := independentAdmissionFixture(t)
	walk := admissionWalkWithVanishingLock(t, lock, nil)
	passes := 0
	err := validateIndependentGit(workspace, func(root string, visit fs.WalkDirFunc) error {
		passes++
		return walk(root, visit)
	})
	if err != nil || passes != 2 {
		t.Fatalf("complete revalidation after disappearance: passes=%d, %v", passes, err)
	}
}

func TestIndependentGitRestartRefusesNewUnsafeMetadata(t *testing.T) {
	for _, attack := range []string{"symlink", "hardlink", "alternate", "missing objects", "gitfile"} {
		t.Run(attack, func(t *testing.T) {
			workspace, lock := independentAdmissionFixture(t)
			metadata := filepath.Join(workspace, ".git")
			foreign := filepath.Join(t.TempDir(), "foreign")
			if err := os.WriteFile(foreign, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			mutate := func() {
				var err error
				switch attack {
				case "symlink":
					err = os.Symlink(foreign, filepath.Join(metadata, "foreign"))
				case "hardlink":
					err = os.Link(foreign, filepath.Join(metadata, "foreign"))
				case "alternate":
					err = os.MkdirAll(filepath.Join(metadata, "objects", "info"), 0o700)
					if err == nil {
						err = os.WriteFile(filepath.Join(metadata, "objects", "info", "alternates"), []byte(foreign), 0o600)
					}
				case "missing objects":
					err = os.Remove(filepath.Join(metadata, "objects"))
				case "gitfile":
					err = os.Rename(metadata, metadata+"-saved")
					if err == nil {
						err = os.WriteFile(metadata, []byte("gitdir: "+metadata+"-saved\n"), 0o600)
					}
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			err := validateIndependentGit(workspace, admissionWalkWithVanishingLock(t, lock, mutate))
			if err == nil || errors.Is(err, errIndependentGitChanged) {
				t.Fatalf("fresh validation did not refuse %s: %v", attack, err)
			}
		})
	}
}

func TestIndependentGitRestartBoundsPersistentChurn(t *testing.T) {
	workspace, lock := independentAdmissionFixture(t)
	walk := admissionWalkWithVanishingLock(t, lock, nil)
	passes := 0
	err := validateIndependentGit(workspace, func(root string, visit fs.WalkDirFunc) error {
		passes++
		if err := os.WriteFile(lock, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return walk(root, visit)
	})
	if !errors.Is(err, errIndependentGitChanged) || passes != 3 {
		t.Fatalf("persistent metadata mutation admitted or unbounded: passes=%d, %v", passes, err)
	}
}

// Git gives a new object its name by hard link and then removes the temporary name, so for a moment
// the object has two names, both inside the fork's own .git. A host command that inspects the fork
// at that moment looks again and finds one. Each pass still inspects everything.
func TestIndependentGitLooksAgainAtAnObjectGitIsPublishing(t *testing.T) {
	workspace, lock := independentAdmissionFixture(t)
	object := filepath.Join(filepath.Dir(lock), "4f", "63ea129f3bdda4404c3ad93f419a37929809c5")
	temporary := filepath.Join(filepath.Dir(object), "tmp_obj_hO7fRn")
	if err := os.MkdirAll(filepath.Dir(object), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(temporary, []byte("object"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(temporary, object); err != nil {
		t.Fatal(err)
	}
	passes := 0
	err := validateIndependentGit(workspace, func(root string, visit fs.WalkDirFunc) error {
		passes++
		if passes == 2 { // Git has removed the temporary name by now
			if err := os.Remove(temporary); err != nil {
				t.Fatal(err)
			}
		}
		return filepath.WalkDir(root, visit)
	})
	if err != nil || passes != 2 {
		t.Fatalf("an object met while Git published it: passes=%d, %v; want it accepted on the second", passes, err)
	}
}

// A second name that stays is what the check exists to refuse: a hard link to a file outside the
// fork would let the host's Git write through it. Every pass meets it, and the refusal names it.
func TestIndependentGitRefusesALinkThatStays(t *testing.T) {
	workspace, lock := independentAdmissionFixture(t)
	foreign := filepath.Join(t.TempDir(), "foreign")
	if err := os.WriteFile(foreign, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	planted := filepath.Join(filepath.Dir(lock), "planted")
	if err := os.Link(foreign, planted); err != nil {
		t.Fatal(err)
	}
	passes := 0
	err := validateIndependentGit(workspace, func(root string, visit fs.WalkDirFunc) error {
		passes++
		return filepath.WalkDir(root, visit)
	})
	if err == nil || errors.Is(err, errIndependentGitChanged) || err.Error() != "isolated Git metadata is not independently owned: "+planted || passes != 3 {
		t.Fatalf("a hard link that stays: passes=%d, %v; want it refused by name after three", passes, err)
	}
}

type permissionDeniedAdmissionEntry struct{ fs.DirEntry }

func (permissionDeniedAdmissionEntry) Info() (fs.FileInfo, error) {
	return nil, os.ErrPermission
}

func TestIndependentGitRestartDoesNotRetryOtherFailures(t *testing.T) {
	for _, failure := range []string{"entry permission", "walk permission", "walk missing", "required objects disappears"} {
		t.Run(failure, func(t *testing.T) {
			workspace, lock := independentAdmissionFixture(t)
			passes := 0
			err := validateIndependentGit(workspace, func(root string, visit fs.WalkDirFunc) error {
				passes++
				if failure == "walk permission" {
					return visit(root, nil, os.ErrPermission)
				}
				if failure == "walk missing" {
					return visit(root, nil, os.ErrNotExist)
				}
				return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
					if failure == "required objects disappears" && path == filepath.Dir(lock) && err == nil {
						if err := os.Remove(lock); err != nil {
							t.Fatal(err)
						}
						if err := os.Remove(path); err != nil {
							t.Fatal(err)
						}
					}
					if path == lock && err == nil {
						entry = permissionDeniedAdmissionEntry{entry}
					}
					return visit(path, entry, err)
				})
			})
			if err == nil || passes != 1 || errors.Is(err, errIndependentGitChanged) {
				t.Fatalf("non-transient failure retried or admitted: passes=%d, %v", passes, err)
			}
		})
	}
}
