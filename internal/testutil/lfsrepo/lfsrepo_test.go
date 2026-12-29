package lfsrepo

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func TestGitLFSFillsTheOtherForms(t *testing.T) {
	program, err := exec.LookPath("git-lfs")
	if err != nil {
		t.Skip("git-lfs is not installed")
	}
	repo, _ := gitrepo.New(t)
	pointer, object := Pointer(Secret)
	write(t, filepath.Join(repo, object), Secret)
	for name, form := range OtherForms(pointer) {
		smudge := exec.Command(program, "smudge")
		smudge.Dir, smudge.Env, smudge.Stdin = repo, gitrepo.Environ(), strings.NewReader(form)
		if out, err := smudge.Output(); err != nil || string(out) != Secret {
			t.Errorf("%s: git lfs smudge writes %.70q, %v", name, out, err)
		}
	}
}
