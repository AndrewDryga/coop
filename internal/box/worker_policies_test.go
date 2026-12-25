package box

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
)

func TestWorkerPolicyCopies(t *testing.T) {
	pinHome(t)
	spec, head := workerCheckoutFixture(t)
	cfg := &config.Config{ConfigDir: t.TempDir()}
	open := func() *GateCheckout {
		g, _, err := OpenForkWorker(cfg, runtime.Runtime{}, spec, head, "")
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	g := open()
	defer func() {
		if g != nil {
			if err := g.Close(); err != nil {
				t.Error(err)
			}
		}
	}()
	source := filepath.Join(t.TempDir(), "snapshot")
	if err := os.WriteFile(source, []byte("keep\n"), 0700); err != nil {
		t.Fatal(err)
	}
	policy := Mount{Kind: Policy, Target: "/src/.coopignore", RO: true, Source: source, Spellings: []string{".COOPIGNORE", ".CoopIgnore"}}
	mount := func(m Mount) Mount {
		plan := []Mount{m}
		if err := g.draft.pinPolicies(plan); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(g.draft.covers, []string{plan[0].Source}) {
			t.Fatal("unexpected allowance")
		}
		return plan[0]
	}
	// A legacy snapshot of another policy must not select the long path for all of them.
	legacy := policy
	legacy.Spellings = nil
	legacy.Target = "/src/other/.coopignore"
	old := mount(legacy)
	legacy.Spellings = policy.Spellings
	if mount(legacy).Source != old.Source {
		t.Fatal("lost a parked pin")
	}
	before, err := g.draft.state.ReadFile(workerDraftFile)
	if err != nil {
		t.Fatal(err)
	}
	first := mount(policy)
	if len(first.Source) >= len(old.Source) || strings.HasPrefix(first.Source, g.draft.state.Name()+"/") {
		t.Fatalf("policy still repeats assignment path %q", first.Source)
	}
	args := RenderMounts([]Mount{first}, "", "")
	if len(args) != 6 {
		t.Fatal(args)
	}
	for _, target := range policy.targets() {
		if !slices.Contains(args, first.Source+":"+target+":ro") {
			t.Fatal(args)
		}
	}
	after, err := g.draft.state.ReadFile(workerDraftFile)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("policy creation changed worker record")
	}
	original, err := os.Stat(first.Source)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.ParkWorker(); err != nil {
		t.Fatal(err)
	}
	g = open()
	second := mount(policy)
	now, err := os.Stat(second.Source)
	if err != nil || !os.SameFile(original, now) {
		t.Fatal("policy changed on resume")
	}
	if err := os.WriteFile(source, []byte("next\n"), 0700); err != nil {
		t.Fatal(err)
	}
	next := mount(policy)
	if next.Source == first.Source {
		t.Fatal("old bytes reused")
	}
	if err := os.Chmod(source, 0600); err != nil {
		t.Fatal(err)
	}
	changed := mount(policy)
	if changed.Source == next.Source {
		t.Fatal("old mode reused")
	}
	if err := os.WriteFile(changed.Source, []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := g.draft.pinPolicies([]Mount{policy}); err == nil {
		t.Fatal("accepted a changed file")
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	g = nil
	if _, err := os.Lstat(filepath.Dir(first.Source)); !os.IsNotExist(err) {
		t.Fatalf("pin cleanup: %v", err)
	}
}

func TestWorkerPolicyConcurrentPublication(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if _, err := pinWorkerPolicy(root, "pin", []byte("one"), 0600); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if err := root.Link("pin", "extra"); err != nil {
		t.Fatal(err)
	}
	if _, err := pinWorkerPolicy(root, "pin", []byte("one"), 0600); err == nil {
		t.Fatal("accepted multiply linked policy")
	}
}
