package box

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// A run lists, after its box has ended, a branch that was deleted while it ran, with the command
// that restores it. A caller that prints the list itself gets none from the run, and neither does
// a quiet batch run. The container here is a script that deletes the branch as a box could.
func TestRunListsGitStateChangedWhileTheBoxRan(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	for _, tc := range []struct {
		name   string
		change func(*RunSpec)
		lists  bool
	}{
		{"a run", func(*RunSpec) {}, true},
		{"a run whose caller prints the list", func(spec *RunSpec) { spec.GitChangesByCaller = true }, false},
		{"a quiet batch run", func(spec *RunSpec) { spec.Quiet = true }, false},
		{"a read-only checkout", func(spec *RunSpec) { spec.RepoReadOnly = true }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(ServiceStateRootEnv, t.TempDir())
			repo, git := gitrepo.New(t)
			if err := os.WriteFile(filepath.Join(repo, "one"), []byte("one\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			git("add", "-A")
			git("commit", "-qm", "one")
			git("branch", "topic")
			topic := forkspace.GitOut(repo, "rev-parse", "topic")
			shim := filepath.Join(t.TempDir(), "docker")
			script := "#!/bin/sh\nif [ \"$1\" = run ]; then git -C " + strconv.Quote(repo) + " branch -q -D topic; fi\n"
			if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
			spec := RunSpec{Image: "i", Repo: repo, Cmd: []string{"true"}, Batch: true}
			tc.change(&spec)
			out := captureStderr(t, func() {
				if code, err := Run(cfg, runtime.Runtime{Name: shim}, spec); err != nil || code != 0 {
					t.Errorf("Run = (%d, %v), want success", code, err)
				}
			})
			want := forkspace.GitChangesHeading + "\n" +
				"  refs/heads/topic · gone, was " + topic[:7] + ", old commit exists\n" +
				"    git update-ref refs/heads/topic " + topic + "\n"
			if tc.lists && !strings.HasSuffix(out, want) {
				t.Errorf("the run printed\n%s\nwant it to end with\n%s", out, want)
			}
			if !tc.lists && strings.Contains(out, forkspace.GitChangesHeading) {
				t.Errorf("the run printed the list:\n%s", out)
			}
		})
	}
}
