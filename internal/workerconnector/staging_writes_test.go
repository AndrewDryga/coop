//go:build stagingbench

package workerconnector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// Run with tools/staging-writes.py. Compilation and construction of the local
// remote are outside the measurement. Every stage goes through the real connector.
func TestStagingWrites(t *testing.T) {
	mib, err := strconv.Atoi(os.Getenv("COOP_STAGING_BENCH_MIB"))
	if err != nil || mib < 1 || mib > 4096 {
		t.Fatal("run tools/staging-writes.py with a fixture of 1 to 4096 MiB")
	}
	ctx := context.Background()
	remote, git := gitrepo.New(t)
	for i := range mib {
		// Each blob is distinct, compressible and exactly 1 MiB on checkout.
		// Small Git packs keep the write boundary of the checkout visible.
		hash := sha256.Sum256([]byte(strconv.Itoa(i)))
		data := bytes.Repeat(hash[:], (1<<20)/len(hash))
		if err := os.WriteFile(filepath.Join(remote, fmt.Sprintf("blob-%04d", i)), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(remote, "version")
	commit := func(value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		git("add", ".")
		git("commit", "-qm", value)
	}
	revision := func(expression string) string {
		t.Helper()
		value, err := sourceGitValue(ctx, remote, "", "file", "rev-parse", expression)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	source := testJobSource()
	freeze := func() {
		head := revision("HEAD")
		source.Binding.SelectedCommit, source.Binding.DefaultCommit, source.Binding.BaseCommit = head, head, head
		source.Binding.AdmittedTree = revision("HEAD^{tree}")
	}
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	stager := &privateJobSourceStager{transport: &jobSourceGrantFixture{}, stateRoot: root, remoteForTest: remote}
	stage := func() error { return stager.Stage(ctx, "job:benchmark", source) }
	counter := func() int64 {
		t.Helper()
		if runtime.GOOS == "linux" {
			stats, err := os.ReadFile("/proc/self/io")
			if err != nil {
				t.Fatal(err)
			}
			for line := range strings.SplitSeq(string(stats), "\n") {
				if value, found := strings.CutPrefix(line, "write_bytes: "); found {
					n, err := strconv.ParseInt(value, 10, 64)
					if err != nil {
						t.Fatal(err)
					}
					return n
				}
			}
			t.Fatal("kernel I/O accounting has no write_bytes counter")
		}
		cmd := exec.Command("python3", "../../tools/staging-writes.py", "--read-counter")
		result, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("read write counter: %v: %s", err, result)
		}
		n, err := strconv.ParseInt(strings.TrimSpace(string(result)), 10, 64)
		if err != nil {
			t.Fatalf("invalid write counter %q: %v", result, err)
		}
		return n
	}
	measure := func(name string, operation func() error) {
		t.Helper()
		start := counter()
		began := time.Now()
		if err := operation(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		elapsed := time.Since(began)
		written := counter() - start
		if written < 0 {
			t.Fatalf("%s: write counter reset", name)
		}
		t.Logf("phase=%s checkout_mib=%d written_bytes=%d seconds=%.3f", name, mib, written, elapsed.Seconds())
	}

	commit("first")
	freeze()
	measure("cold", stage)
	source.Binding.ResolvedAt = source.Binding.ResolvedAt.Add(time.Minute)
	measure("same-revision-new-receipt", stage)
	commit("second")
	freeze()
	measure("one-file-changed", stage)
	key, err := source.StagingKey()
	if err != nil {
		t.Fatal(err)
	}
	sourcePath := filepath.Join(root, "job-sources", key, "repository")
	measure("writable-workspace", func() error {
		ws, err := forkspace.SetupStagedWritableContext(ctx, sourcePath, "bench", source.Binding.SelectedCommit)
		if err != nil {
			return err
		}
		actual, err := os.ReadFile(filepath.Join(ws, "version"))
		if err == nil && string(actual) != "second\n" {
			return fmt.Errorf("writable workspace has unexpected content %q", actual)
		}
		return err
	})
}
