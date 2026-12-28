package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/acpctl"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/dockersock"
)

// Exercise a real descriptor handoff and reload, including the case
// where the child exits before the next provider starts.
func TestEditorLeaseProcess(t *testing.T) {
	if repo := os.Getenv("COOP_TEST_EDITOR_PROJECT"); repo != "" {
		lease, err := inheritedEditorLease()
		if err != nil || lease == nil || os.Getenv(editorLeaseEnv) != "" {
			t.Fatalf("inherit: %v", err)
		}
		defer lease.file.Close()
		cfg := &config.Config{ConfigDir: os.Getenv("HOME"), LocalDir: os.Getenv("XDG_STATE_HOME")}
		rt := runtime.Runtime{Name: filepath.Join(cfg.ConfigDir, "docker")}
		spec := box.RunSpec{Ctx: t.Context(), Repo: repo, Workdir: repo, ActivityRepo: repo, ActivitySession: acpSessionID(), ActivityKind: forkspace.ExecutionACP, SupervisorID: os.Getenv("COOP_ACP_SUPERVISOR")}
		g, run, err := box.AttachEditorCheckout(cfg, rt, spec, lease.key, lease.file)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := g.Close(); err != nil {
				t.Error(err)
			}
		}()
		if run.Repo == repo || run.Workdir != repo {
			t.Fatal("editor paths changed")
		}
		if spec.SupervisorID == "unused" {
			return
		}
		file := filepath.Join(run.Repo, "source")
		if spec.SupervisorID == "first" {
			if err := os.WriteFile(file, []byte("staged"), 0644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("git", "-C", run.Repo, "add", "source")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s: %v", out, err)
			}
		} else {
			if text := forkspace.GitOut(run.Repo, "show", ":source"); text != "staged" {
				t.Fatalf("lost index: %q", text)
			}
			if err := os.WriteFile(file, []byte("working"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", dockersock.Serve(t, func() (dockersock.Info, error) {
		return dockersock.Info{ID: "editor", ServerVersion: "29.4.0", KernelVersion: "fixture", OSType: "linux", Architecture: "aarch64"}, nil
	}))
	cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
	t.Setenv("HOME", cfg.ConfigDir)
	t.Setenv("XDG_STATE_HOME", cfg.LocalDir)
	rt := runtime.Runtime{Name: filepath.Join(cfg.ConfigDir, "docker")}
	const docker = `#!/bin/sh
case " $* " in
  *' ps '*|*' network ls '*|*' volume ls '*) exit 0;;
  *' container ls --all --no-trunc --format {{.ID}} --filter label=coop.sup=second '*|*'label=coop.sup=unused ') exit 0;;
  *) exit 2;;
esac
`
	if err := os.WriteFile(rt.Name, []byte(docker), 0700); err != nil {
		t.Fatal(err)
	}
	dir, git := gitRepo(t)
	git("commit", "--allow-empty", "-m", "base")
	repo, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.RepoOverride = repo
	var key string
	for _, id := range []string{"unused", "first", "second"} {
		a := &app{cfg: cfg, rt: rt}
		if key != "" {
			a.acpResume = &acpctl.ResumeState{Checkout: key}
		}
		if err := a.prepareEditorSession(repo, id); err != nil || a.editor == nil {
			t.Fatalf("prepare: %v", err)
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestEditorLeaseProcess$")
		cmd.Env = append(cleanACPChildEnv(os.Environ()), "COOP_TEST_EDITOR_PROJECT="+repo, "COOP_ACP_INNER=1", "COOP_ACP_SUPERVISOR="+id)
		file, err := a.lendEditor(t.Context(), cmd, &cmd.Env, "codex", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.CombinedOutput()
		file.Close()
		if err != nil {
			t.Fatalf("child: %v: %s", err, out)
		}
		if got := forkspace.GitOut(repo, "ls-files", "source"); got != "" {
			t.Fatal("published staging early")
		}
		if id == "second" {
			if due, pack, notice := a.editor.idleWork(t.Context(), false); due || !pack || notice != "" {
				t.Fatal("initial idle must allow maintenance without publishing staging")
			}
			if due, pack, notice := a.editor.idleWork(t.Context(), true); !due || pack || notice != "" {
				t.Fatal("missed staging")
			}
			if err := a.checkpointEditor(nil, &acpctl.Control{}, false); err != nil {
				t.Fatal(err)
			}
			if forkspace.GitOut(repo, "show", ":source") != "staged" {
				t.Fatal("still waiting on editor disconnect")
			}
			cmd := exec.Command(os.Args[0])
			ref, err := a.lendEditor(t.Context(), cmd, &cmd.Env, "codex", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			ref.Close()
			if due, pack, notice := a.editor.idleWork(t.Context(), true); due || !pack || notice != "" {
				t.Fatal("repeated checkpoint")
			}
		}
		next, err := a.finishEditor(nil, id == "first")
		if err != nil || next == "" || key != "" && next != key {
			t.Fatalf("finish: %q: %v", next, err)
		}
		if id == "unused" {
			rows, err := box.SavedCheckouts(repo)
			if err != nil || len(rows) != 0 {
				t.Fatalf("retained unused editor %v %v", rows, err)
			}
			continue
		}
		key = next
	}
	data, err := os.ReadFile(filepath.Join(repo, "source"))
	if err != nil || string(data) != "working" || forkspace.GitOut(repo, "show", ":source") != "staged" {
		t.Fatalf("final work: %s: %v", data, err)
	}
}
