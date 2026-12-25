package box

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
)

func editorFixture(t *testing.T) (*config.Config, runtime.Runtime, RunSpec) {
	t.Helper()
	projectBuildEndpoint(t)
	script := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncase \" $* \" in *' ps '*) exit 0;; *) exit 2;; esac\n"), 0700); err != nil {
		t.Fatal(err)
	}
	repo, _, _, _ := sourcePair(t)
	spec := RunSpec{Ctx: t.Context(), Repo: repo, Workdir: repo, ActivityRepo: repo, ActivitySession: "acp-original", ActivityKind: forkspace.ExecutionACP}
	return &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}, runtime.Runtime{Name: script}, spec
}

func TestEditorCheckoutHandoff(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	launch, cancel := context.WithCancel(t.Context())
	spec.Ctx = launch
	defer cancel()
	editor, err := OpenEditorCheckout(cfg, rt, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	key := editor.Key()
	var refs []*os.File
	attach := func(editor *EditorCheckout, spec RunSpec) (*GateCheckout, RunSpec) {
		t.Helper()
		lease, err := editor.Lend()
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, lease)
		t.Cleanup(func() { lease.Close() })
		other, err := os.Open(lease.Name())
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		if g, _, err := AttachEditorCheckout(cfg, rt, spec, key, other); err == nil {
			g.Close()
			t.Fatal("accepted unrelated descriptor")
		}
		wrong := spec
		wrong.ActivitySession = "different"
		if g, _, err := AttachEditorCheckout(cfg, rt, wrong, key, lease); err == nil {
			g.Close()
			t.Fatal("accepted wrong supervisor")
		}
		g, run, err := AttachEditorCheckout(cfg, rt, spec, key, lease)
		if err != nil {
			t.Fatal(err)
		}
		if run.Workdir != spec.Repo || run.Repo == spec.Repo || !g.accepts(run) {
			t.Fatal("lost editor binding")
		}
		if err := g.PublishSession(t.Context()); err == nil {
			t.Fatal("published in a child")
		}
		return g, run
	}
	active, first := attach(editor, spec)
	spec.ActivityRole = forkspace.ExecutionRoleWarm
	spare, second := attach(editor, spec)
	if first.Repo != second.Repo {
		t.Fatal("split editor checkout")
	}
	putHostFile(t, first.Repo, "source", "staged", 0644)
	localFixtureGit(t, first.Repo, "add", "source")
	if err := active.bindServices(editor.rt, first.Repo, "original"); err != nil || active.stopServices != nil {
		t.Fatalf("child acquired service cleanup: %v", err)
	}
	if err := active.bindServices(editor.rt, first.Repo, "different"); err == nil {
		t.Fatal("changed service owner")
	}
	if err := active.Close(); err != nil {
		t.Fatal(err)
	}
	if got := localFixtureGit(t, second.Repo, "show", ":source"); got != "staged" {
		t.Fatalf("warm handoff lost staging: %s", got)
	}
	if err := spare.Close(); err != nil {
		t.Fatal(err)
	}
	for _, lease := range refs {
		lease.Close()
	}
	cancel()
	spec.Ctx = t.Context()
	owner, err := editor.Stop(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := editor.Lend(); err == nil {
		t.Fatal("resurrected stopped session")
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	spec.ActivitySession = "acp-after-reload"
	editor, err = OpenEditorCheckout(cfg, rt, spec, key)
	if err != nil {
		t.Fatal(err)
	}
	fresh, run := attach(editor, spec)
	if run.Repo != first.Repo {
		t.Fatal("reload lost private work")
	}
	putHostFile(t, run.Repo, "source", "working", 0644)
	if err := fresh.Close(); err != nil {
		t.Fatal(err)
	}
	owner, err = editor.Stop(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.PublishSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertSource(t, spec.Repo, "source", "working")
	if got := localFixtureGit(t, spec.Repo, "show", ":source"); got != "staged" {
		t.Fatalf("publication lost staging: %s", got)
	}
}

func TestEditorCheckoutRequiresRetirement(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	editor, err := OpenEditorCheckout(cfg, rt, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	lease, err := editor.Lend()
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	child, _, err := AttachEditorCheckout(cfg, rt, spec, editor.Key(), lease)
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	if g, err := editor.Stop(context.Background(), nil); err == nil || g != nil {
		t.Fatal("published with live child")
	}
	if _, err := editor.Stop(t.Context(), nil); !errors.Is(err, ErrHostFilesChanged) {
		t.Fatal("stopped twice")
	}
}
