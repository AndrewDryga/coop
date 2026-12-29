// Package lfsrepo makes projects with Git LFS files for the tests of the copies co:op gives to boxes.
package lfsrepo

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// Attributes gives every .bin file to Git LFS. Kept is the payload of kept.bin, the project's own file, and
// Secret the one leak.bin only names.
const (
	Attributes = "*.bin filter=lfs diff=lfs merge=lfs -text\n"

	Kept   = "the project's own picture"
	Secret = "another branch's picture"
)

// Pointer is what Git LFS commits for payload, and where a repository keeps the payload.
func Pointer(payload string) (pointer, object string) {
	oid := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	return fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oid, len(payload)),
		filepath.Join(".git", "lfs", "objects", oid[:2], oid[2:4], oid)
}

// OtherForms is the pointer in the forms that Git LFS fills too, though it writes none of them.
func OtherForms(pointer string) map[string]string {
	return map[string]string{
		"CRLF":             strings.ReplaceAll(pointer, "\n", "\r\n"),
		"blank lines":      "\n" + strings.ReplaceAll(pointer, "\n", "\n\n"),
		"blank characters": "\u00a0\v\t " + pointer + "\f\u2028",
		"no last line end": strings.TrimSuffix(pointer, "\n"),
		"long blank end":   pointer + strings.Repeat("\n", 3000),
		"hawser":           strings.Replace(pointer, "git-lfs", "hawser", 1),
		"git-media":        strings.Replace(pointer, "https://git-lfs.github.com/spec/v1", "http://git-media.io/v/2", 1),
		"size with a sign": strings.Replace(pointer, "size ", "size +", 1),
		"size with a zero": strings.Replace(pointer, "size ", "size 0", 1),
	}
}

// CommitWithheld commits kept.bin and leak.bin to the project's branch. Both payloads are in the project's
// store, and leak.bin's is on record as one that the fork which landed its pointer did not have.
func CommitWithheld(t *testing.T, project string) {
	t.Helper()
	env := append(gitrepo.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	kept, keptObject := Pointer(Kept)
	leak, leakObject := Pointer(Secret)
	attributes, err := os.ReadFile(filepath.Join(project, ".gitattributes"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if !strings.Contains(string(attributes), Attributes) {
		attributes = append(attributes, Attributes...)
	}
	for name, data := range map[string]string{
		".gitattributes": string(attributes),
		"kept.bin":       kept, "leak.bin": leak, keptObject: Kept, leakObject: Secret,
	} {
		write(t, filepath.Join(project, name), data)
	}
	before := forkspace.GitOut(project, "rev-parse", "HEAD")
	git("-C", project, "add", ".gitattributes", "kept.bin", "leak.bin")
	git("-C", project, "commit", "-qm", "pictures", "--only", ".gitattributes", "kept.bin", "leak.bin")
	fork := filepath.Join(t.TempDir(), "fork")
	git("clone", "-q", "--no-checkout", project, fork)
	write(t, filepath.Join(fork, keptObject), Kept)
	if err := forkspace.WithholdAbsentLFS(t.Context(), fork, project, before, forkspace.GitOut(project, "rev-parse", "HEAD")); err != nil {
		t.Fatal(err)
	}
}

// FillFiles does what git lfs checkout does in the project after CommitWithheld: it fills every pointer
// whose payload the project's store holds, leak.bin too.
func FillFiles(t *testing.T, project string) {
	t.Helper()
	write(t, filepath.Join(project, "kept.bin"), Kept)
	write(t, filepath.Join(project, "leak.bin"), Secret)
}

// CheckWithheld fails the test unless the copy at dir has the payload of kept.bin and not that of leak.bin.
// It also checks the working files. Without files they may be absent or pointers, as in a copy whose files a
// box or a later step writes.
func CheckWithheld(t *testing.T, dir string, files bool) {
	t.Helper()
	leak, leakObject := Pointer(Secret)
	_, keptObject := Pointer(Kept)
	if _, err := os.Lstat(filepath.Join(dir, leakObject)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s holds the withheld payload: %v", dir, err)
	}
	want := map[string]string{keptObject: Kept}
	if files {
		want["kept.bin"], want["leak.bin"] = Kept, leak
	} else if got, err := os.ReadFile(filepath.Join(dir, "leak.bin")); !errors.Is(err, os.ErrNotExist) && string(got) != leak {
		t.Errorf("leak.bin in %s holds %.70q (%v), want no file or its pointer", dir, got, err)
	}
	for name, payload := range want {
		if got, err := os.ReadFile(filepath.Join(dir, name)); string(got) != payload {
			t.Errorf("%s in %s holds %.70q (%v), want %q", name, dir, got, err, payload)
		}
	}
}

func write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}
