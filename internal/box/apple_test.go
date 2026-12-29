package box

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/runtime"
)

func TestAppleCancelledLaunchReleasesWaitingGuest(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ready"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		releasing, resume := make(chan struct{}), make(chan struct{})
		a := &appleAdmission{dir: dir, releaseInit: func() error {
			close(releasing)
			<-resume
			return nil
		}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		a.run(ctx, func(child context.Context) (int, error) {
			<-releasing
			cancel()
			synctest.Wait()
			if _, err := os.Stat(filepath.Join(dir, "cancel")); err != nil {
				t.Error("guest left waiting during image release", err)
			}
			close(resume)
			return -1, child.Err()
		})
		if _, err := os.Stat(filepath.Join(dir, "admit")); !os.IsNotExist(err) {
			t.Fatal("cancelled guest was admitted")
		}
	})
}

func TestAppleImageLayerRejectsLockedChanges(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kind    byte
		allowed bool
	}{
		{"opt/tools/program", tar.TypeReg, true},
		{"opt/", tar.TypeDir, true},
		{"opt/clients/bin/tool", tar.TypeReg, false},
		{"opt/clients", tar.TypeReg, false},
		{"opt/.wh.clients", tar.TypeReg, false},
		{"opt/.wh..wh..opq", tar.TypeReg, false},
		{".wh.opt", tar.TypeReg, false},
		{"opt", tar.TypeSymlink, false},
	} {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		if err := tw.WriteHeader(&tar.Header{Name: tc.name, Typeflag: tc.kind, Mode: 0755}); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		digest := fmt.Sprintf("sha256:%x", sha256.Sum256(buf.Bytes()))
		check := func(id string) error {
			return checkAppleLayer(t.Context(), bytes.NewReader(buf.Bytes()), id, []string{"/opt/clients"})
		}
		if err := check(digest); (err == nil) != tc.allowed {
			t.Errorf("layer %s: %v", tc.name, err)
		}
		if check("wrong") == nil {
			t.Fatal("accepted a mismatched digest")
		}
	}
}

func TestAppleRequiresFilteredCapture(t *testing.T) {
	if checkApplePolicy(egress.Snapshot{Mode: egress.Open}) == nil {
		t.Fatal("accepted open policy")
	}
	if _, err := applePolicy(nil, nil, RunSpec{}); err == nil {
		t.Fatal("no policy")
	}
}

func TestAppleBridgeCloseAndProxyBudget(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	released := 0
	conn := &appleProxyConn{Conn: a, release: sync.OnceFunc(func() { released++ })}
	_ = conn.Close()
	_ = conn.Close()
	if released != 1 {
		t.Fatal("connection budget leaked")
	}
	ctx, cancel := context.WithCancel(t.Context())
	bridge := appleBridge{ctx: ctx, cancel: cancel}
	_ = bridge.Close()
	if _, err := bridge.Accept(); err != net.ErrClosed {
		t.Fatal(err)
	}
}

func TestAppleCachesAreSharedOnlyWithinTheirScope(t *testing.T) {
	cfg := &config.Config{LocalDir: t.TempDir()}
	root, err := appleCacheRoot(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	cache, err := appleCacheDir(cfg, "coop-cache-demo")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := appleCacheDir(cfg, "coop-cache-demo"); err != nil || again != cache {
		t.Fatalf("cache not reusable: %s %v", again, err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(cache, "link")); err != nil {
		t.Fatal(err)
	}
	for _, src := range []string{cache, filepath.Join(cache, "link")} {
		if _, err := appleCacheRoot(cfg, []string{"-v", src + ":/extra"}); err == nil {
			t.Errorf("accepted extra bind from %s", src)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, "coop-cache-link")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"coop-cache-link", "coop-cache-x/../other"} {
		if _, err := appleCacheDir(cfg, name); err == nil {
			t.Errorf("accepted unsafe cache %q", name)
		}
	}
	checkout, fork := t.TempDir(), t.TempDir()
	folder := func(repo string) string {
		mounts := []Mount{{Source: privateVolume(repo, "node_modules", ""), Kind: Private}}
		if err := applePrivateFolders(cfg.LocalDir, repo, mounts); err != nil {
			t.Fatal(err)
		}
		return mounts[0].Source
	}
	own, other := folder(checkout), folder(fork)
	if own == other || own != folder(checkout) {
		t.Fatal("private folders must belong to one checkout")
	}
	if err := os.Symlink(own, filepath.Join(other, "alias")); err != nil {
		t.Fatal(err)
	}
	if n, err := removeApplePrivateFolders(cfg.LocalDir, fork); err != nil || n != 1 {
		t.Fatalf("remove fork folders: %d %v", n, err)
	}
	if _, err := os.Stat(other); !os.IsNotExist(err) {
		t.Fatalf("fork still present: %v", err)
	}
	for _, dir := range []string{own, cache, outside} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatal(err)
		}
	}
}

func TestApplePrivateFoldersWaitForAutoRemoval(t *testing.T) {
	checkout := realTempDir(t)
	cli := filepath.Join(t.TempDir(), "container")
	script := fmt.Sprintf(`#!/bin/sh
if mkdir "$0.seen" 2>/dev/null; then
  echo '[{"id":"retiring","configuration":{"labels":{"%s":"%s"}}}]'
else
  echo '[]'
fi
`, LabelPrivateCheckout, applePrivateName(checkout))
	if err := os.WriteFile(cli, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := RemovePrivateVolumes(t.Context(), runtime.Runtime{Name: cli}, checkout); err != nil {
		t.Fatalf("retiring VM: %v", err)
	}
	if _, err := os.Stat(cli + ".seen"); err != nil {
		t.Fatal(err)
	}
}

func TestApplePrivateFoldersRefuseCleanupWithLiveVM(t *testing.T) {
	checkout := realTempDir(t)
	cli := filepath.Join(t.TempDir(), "container")
	script := fmt.Sprintf(`#!/bin/sh
echo '[{"id":"active","configuration":{"labels":{"%s":"%s"}}}]'
`, LabelPrivateCheckout, applePrivateName(checkout))
	if err := os.WriteFile(cli, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := RemovePrivateVolumes(t.Context(), runtime.Runtime{Name: cli}, checkout); err == nil || !strings.Contains(err.Error(), "still uses") {
		t.Fatalf("live box did not prevent cleanup: %v", err)
	}
}

func TestAppleProjectGateLease(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "coop-cache-example")
	gate := newProjectGate(cache)
	release := requestGate(t, t.Context(), gate, 'G').stop
	requestGate(t, t.Context(), gate, 'G')
	requestGate(t, t.Context(), gate, 'W').stop()
	requestGate(t, t.Context(), newProjectGate(cache+"-isolated"), 'G')
	release()
	requestGate(t, t.Context(), gate, 'G')
	requestGate(t, t.Context(), gate, 'W').stop()
}

// A draft or sign-in has no project to mount, but still needs a guard for network rules.
func TestAppleGuardPlan(t *testing.T) {
	project := []Mount{{Kind: Bind, Source: "/project", Target: "/workspace"}}
	for _, tc := range []struct {
		name       string
		spec       RunSpec
		restricted bool
		guard      bool
		folders    int
	}{
		{"agent", RunSpec{}, true, true, 1},
		{"agent with open network", RunSpec{}, false, true, 1},
		{"draft with network rules", RunSpec{FormatCorrection: true}, true, true, 0},
		{"draft with open network", RunSpec{FormatCorrection: true}, false, false, 0},
		{"sign-in with network rules", RunSpec{Login: true}, true, true, 0},
		{"sign-in with open network", RunSpec{Login: true}, false, false, 0},
		{"grading", RunSpec{GradeSnapshot: true}, true, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guard, folders := appleGuardPlan(tc.spec, tc.restricted, project)
			if guard != tc.guard || len(folders) != tc.folders {
				t.Fatalf("guard %v with %d folders, want %v with %d", guard, len(folders), tc.guard, tc.folders)
			}
		})
	}
}

func TestAppleBootReleasesTagsBeforeAdmission(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "booted"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		released := make(chan struct{}, 2)
		release := func() error { released <- struct{}{}; return nil }
		var reviewed atomic.Bool
		a := &appleAdmission{dir: dir, releaseInit: release, releaseClient: release,
			reviewVolumes: func(context.Context) error { reviewed.Store(true); return nil }}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- a.admit(ctx, cancel) }()
		for range 2 {
			select {
			case <-released:
			case <-ctx.Done():
				t.Fatal("did not release both tags at boot")
			}
		}
		synctest.Wait()
		if _, err := os.Stat(filepath.Join(dir, "admit")); !os.IsNotExist(err) || reviewed.Load() {
			t.Fatal("booted alone authorized the guest")
		}
		if err := os.WriteFile(filepath.Join(dir, "ready"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil || !reviewed.Load() || len(released) != 0 {
			t.Fatal("expected admission after review without a second unpin", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "admit")); err != nil {
			t.Fatal(err)
		}
	})
}

func TestAppleNeverAdmitsAChangedServiceFolder(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ready"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	changed := errors.New("another folder")
	nothing := func() error { return nil }
	a := &appleAdmission{dir: dir, releaseInit: nothing, releaseClient: nothing, checkFolders: func() error { return changed }}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := a.admit(ctx, cancel); !errors.Is(err, changed) {
		t.Fatalf("admission: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "admit")); !os.IsNotExist(err) {
		t.Fatal("the guest was admitted")
	}
}

func TestApplePolicyDigestCoversFinalPlan(t *testing.T) {
	dir := t.TempDir()
	plan := appleGuestPolicy{Targets: []string{"/workspace"}, Filter: []byte("filter"), Rules: "rules", SSH: true, Observe: true, Direct: true, Ports: []int{8080}}
	a := &appleAdmission{dir: dir, policy: &plan}
	opts, err := a.launchOptions()
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "policy")
	body, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var got appleGuestPolicy
	if json.Unmarshal(body, &got) != nil || !reflect.DeepEqual(got, plan) || !slices.Contains(opts, fmt.Sprintf("coop.policy=%x", sha256.Sum256(body))) {
		t.Fatal("guest plan and launch digest differ")
	}
	if opts, err := a.launchOptions(); err == nil || opts != nil {
		t.Fatal("sealed policy can be replaced")
	}
	if current, err := os.ReadFile(file); err != nil || !bytes.Equal(current, body) {
		t.Fatal("second launch changed the policy", err)
	}
	a = &appleAdmission{dir: file, policy: &plan}
	if opts, err := a.launchOptions(); err == nil || opts != nil {
		t.Fatal("failed policy write still returned launch options")
	}
}
