package box

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/runtime"
)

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
		mounts := []Mount{{Source: privateVolume(repo, "node_modules"), Kind: Private}}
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
	acquire := func(key string, want byte) func() {
		t.Helper()
		host, client := net.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer host.Close()
			serveAppleGate(t.Context(), key, host)
		}()
		stop := sync.OnceFunc(func() { client.Close(); <-done })
		t.Cleanup(stop)
		_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
		var reply [1]byte
		if _, err := io.ReadFull(client, reply[:]); err != nil || reply[0] != want {
			t.Fatalf("slot response %q, want %c: %v", reply, want, err)
		}
		return stop
	}
	release := acquire(cache, 'G')
	acquire(cache, 'G')
	acquire(cache, 'B')()
	acquire(cache+"-isolated", 'G')
	release()
	acquire(cache, 'G')
	acquire(cache, 'B')()
}
