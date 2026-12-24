package box

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func testGateCheckout(t *testing.T, cfg *config.Config, host string) *GateCheckout {
	t.Helper()
	base := forkspace.GitOut(host, "rev-parse", "HEAD")
	g, err := NewGateCheckout(cfg, host, t.TempDir(), t.TempDir(), func(dir string) error {
		if err := forkspace.GitClonePinnedContext(t.Context(), host, dir, base); err != nil {
			return err
		}
		return forkspace.CheckoutIndependent(t.Context(), dir, base, "main")
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := g.Close(); err != nil {
			t.Error(err)
		}
	})
	return g
}

func TestGateCheckoutOwnership(t *testing.T) {
	pinHome(t)
	host, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "base")
	cfg := &config.Config{ConfigDir: t.TempDir()}
	if new(GateCheckout).Validate() == nil {
		t.Fatal("unissued checkout accepted")
	}
	g := testGateCheckout(t, cfg, host)
	if _, err := g.Run(cfg, runtime.Runtime{}, RunSpec{Repo: host, PolicyRepo: host, IsolatedParent: host}); err == nil {
		t.Fatal("shared checkout accepted")
	}
	if _, err := g.Run(cfg, runtime.Runtime{}, RunSpec{Repo: g.Dir(), PolicyRepo: host}); err == nil {
		t.Fatal("non-isolated run accepted")
	}
	metadata := filepath.Join(g.Dir(), ".git")
	if err := os.Rename(metadata, metadata+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(metadata, 0700); err != nil {
		t.Fatal(err)
	}
	spec := RunSpec{Repo: g.Dir(), IsolatedParent: host, PolicyRepo: host, gateCheckout: g}
	if _, err := isolatedMountParents(spec); err == nil {
		t.Fatal("mount admission accepted a replacement")
	}
	if g.checkRoots() == nil {
		t.Fatal("replacement Git directory accepted")
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if g.Validate() == nil {
		t.Fatal("closed checkout accepted")
	}

	g = testGateCheckout(t, cfg, host)
	dir := g.Dir()
	if err := os.Rename(dir, dir+"-old"); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir + "-old")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(dir)
	g.stopServices = func() error { t.Error("cleanup used a replacement path"); return nil }
	if g.checkRoots() == nil || g.Close() == nil {
		t.Fatal("replacement accepted")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal("cleanup touched a replacement", err)
	}
}

func TestGateCheckoutRefusesSharedObjects(t *testing.T) {
	host, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "base")
	for _, link := range []func(string, string) error{os.Link, os.Symlink} {
		g := testGateCheckout(t, &config.Config{}, host)
		if err := link(filepath.Join(host, ".git/config"), filepath.Join(g.Dir(), ".git/shared")); err != nil {
			t.Fatal(err)
		}
		if g.Validate() == nil {
			t.Fatal("accepted shared metadata")
		}
	}
	var path string
	cancelled := errors.New("cancelled")
	_, err := NewGateCheckout(&config.Config{}, host, t.TempDir(), t.TempDir(), func(dir string) error { path = dir; return cancelled })
	if !errors.Is(err, cancelled) || path == "" {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("incomplete checkout left behind", err)
	}
}

func TestGateCheckoutPolicyIsLocal(t *testing.T) {
	pinHome(t)
	host, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "base")
	g := testGateCheckout(t, &config.Config{}, host)
	ctx := context.WithValue(t.Context(), gateCheckoutKey{}, g)
	if gateCheckoutForRoot(ctx, host) != nil {
		t.Fatal("companion inherited the gate policy")
	}
	for _, rel := range []string{".git/config.worktree", ".git/info/sparse-checkout", ".git/info/exclude", ".git/hooks/pre-commit", ".env"} {
		full := filepath.Join(g.Dir(), rel)
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, private := range []bool{true, false} {
		captureCtx := t.Context()
		if private {
			captureCtx = ctx
		}
		s, err := captureRememberedFilesystemSnapshot(captureCtx, g.Dir(), fsfilter.Profile{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.revalidate(); err != nil {
			t.Fatal(err)
		}
		if err := s.revalidateFull(); err != nil {
			t.Fatal(err)
		}
		flags := map[string]uint32{}
		for _, entry := range s.policy.Entries {
			flags[entry.Path] = entry.Flags
		}
		for _, rel := range []string{".git/config", ".git/config.worktree", ".git/info/sparse-checkout"} {
			if (flags[rel] == 0) != private {
				t.Errorf("private=%v %s: flags %d", private, rel, flags[rel])
			}
		}
		for _, rel := range []string{".git/info/exclude", ".git/hooks/pre-commit", ".env"} {
			if flags[rel] == 0 {
				t.Errorf("private=%v %s lost protection", private, rel)
			}
		}
	}
}

func TestGateCheckoutRetainsUnconfirmedConsumers(t *testing.T) {
	host, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "base")
	g := testGateCheckout(t, &config.Config{}, host)
	defer os.RemoveAll(g.Dir())
	if err := g.bindServices(runtime.Runtime{}, g.Dir(), "owner"); err != nil {
		t.Fatal(err)
	}
	if g.bindServices(runtime.Runtime{}, host, "owner") == nil || g.bindServices(runtime.Runtime{}, g.Dir(), "other") == nil {
		t.Fatal("retirement followed a different checkout or project")
	}
	busy := errors.New("still running")
	calls := 0
	g.stopServices = func() error { calls++; return busy }
	if err := g.Validate(); !errors.Is(err, busy) {
		t.Fatal(err)
	}
	if g.Validate() == nil || g.Close() == nil || calls != 1 {
		t.Fatal("unconfirmed retirement treated as success")
	}
	if _, err := os.Stat(filepath.Join(g.Dir(), ".git")); err != nil {
		t.Fatal("lost retained checkout", err)
	}
}
