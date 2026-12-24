package tasks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func outputAssignment(t *testing.T) (*TaskLease, string) {
	t.Helper()
	root := t.TempDir()
	item := taskForLease(t, root, StateInProgress, "worker")
	a, err := AssignLoopTaskOnly([]string{root}, testLeaseOwner(), item.ID)
	if err != nil || a.Lease == nil {
		t.Fatalf("assignment: %v %+v", err, a)
	}
	t.Cleanup(func() {
		if err := a.Lease.Release(); err != nil {
			t.Error(err)
		}
	})
	return a.Lease, item.Dir
}

func TestTaskOutputsSaveOnlyChangedFiles(t *testing.T) {
	lease, host := outputAssignment(t)
	private := t.TempDir()
	write := func(dir, path, body string) { t.Helper(); writeTaskFile(t, filepath.Join(dir, path), body) }
	check := func(dir, path, body string) {
		t.Helper()
		if got, err := os.ReadFile(filepath.Join(dir, path)); err != nil || string(got) != body {
			t.Fatalf("%s = %q, %v", path, got, err)
		}
	}
	write(host, "tmp/resume", "before")
	write(host, "artifacts/unrelated", "before")
	write(host, "screenshots/view/old", "before")
	for _, name := range outputFolders {
		if err := os.CopyFS(filepath.Join(private, name), os.DirFS(filepath.Join(host, name))); err != nil {
			t.Fatal(err)
		}
	}
	out, err := lease.PrepareOutputs(private, nil)
	if err != nil {
		t.Fatal(err)
	}
	check(private, "tmp/resume", "before")
	write(private, "tmp/resume", "resumed")
	write(private, "artifacts/new", "new")
	write(private, "screenshots/view/v1", "new")
	if err := os.Remove(filepath.Join(private, "screenshots/view/old")); err != nil {
		t.Fatal(err)
	}
	write(host, "artifacts/unrelated", "host edit")
	write(host, "artifacts/other", "host addition")
	if err := out.Flush(); err != nil {
		t.Fatal(err)
	}
	check(host, "tmp/resume", "resumed")
	check(host, "artifacts/new", "new")
	check(host, "screenshots/view/v1", "new")
	check(host, "artifacts/unrelated", "host edit")
	check(host, "artifacts/other", "host addition")
	if _, err := os.Stat(filepath.Join(host, "screenshots/view/old")); !os.IsNotExist(err) {
		t.Fatalf("deletion: %v", err)
	}
	write(private, "artifacts/new", "partial")
	write(private, "tmp/resume", "again")
	write(host, "tmp/resume", "conflict")
	if err := out.Flush(); err == nil || !strings.Contains(err.Error(), "also changed") {
		t.Fatalf("conflict: %v", err)
	}
	check(host, "tmp/resume", "conflict")
	check(private, "tmp/resume", "again")
	write(private, "artifacts/new", "new")
	write(host, "tmp/resume", "resumed")
	if err := out.Flush(); err != nil {
		t.Fatal(err)
	}
	check(host, "artifacts/new", "new")
	check(host, "tmp/resume", "again")
	out.Seal()
	write(private, "tmp/resume", "late")
	if err := out.Flush(); err != nil {
		t.Fatal(err)
	}
	check(host, "tmp/resume", "again")
}

func TestTaskOutputsRejectUntrustedTrees(t *testing.T) {
	for _, test := range []string{"metadata", "link", "hardlink", "host redirect", "moved", "replacement", "oversized"} {
		t.Run(test, func(t *testing.T) {
			lease, host := outputAssignment(t)
			private := t.TempDir()
			out, err := lease.PrepareOutputs(private, nil)
			if err != nil {
				t.Fatal(err)
			}
			writeTaskFile(t, filepath.Join(private, "artifacts", "incoming"), "draft")
			src := filepath.Join(private, "tmp", "sample")
			outside := t.TempDir()
			switch test {
			case "metadata":
				writeTaskFile(t, filepath.Join(private, "task.md"), "new")
			case "link":
				err = os.Symlink(outside, src)
			case "hardlink":
				err = os.Link(filepath.Join(host, "task.md"), src)
			case "host redirect":
				err = os.Symlink(outside, filepath.Join(host, "artifacts"))
			case "moved", "replacement":
				err = os.Rename(host, host+"-old")
				if test == "replacement" {
					writeTaskFile(t, filepath.Join(host, "task.md"), "replacement")
				}
			case "oversized":
				writeTaskFile(t, src, "draft")
				err = os.Truncate(src, projectionMaxFileBytes+1)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := out.Flush(); err == nil {
				t.Fatal("imported invalid or stale results")
			}
			for _, path := range []string{filepath.Join(host, "artifacts", "incoming"), filepath.Join(outside, "incoming")} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("unexpected publication %s: %v", path, err)
				}
			}
		})
	}
}

func TestTaskOutputsRecheckAfterStaging(t *testing.T) {
	for _, exists := range []bool{true, false} {
		lease, host := outputAssignment(t)
		draft := t.TempDir()
		path := "artifacts/file"
		if exists {
			for _, dir := range []string{host, draft} {
				writeTaskFile(t, filepath.Join(dir, path), "original")
			}
		}
		calls := 0
		out, err := lease.PrepareOutputs(draft, func(name string) error {
			if name == path {
				calls++
				if calls == 2 {
					writeTaskFile(t, filepath.Join(host, path), "concurrent")
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		writeTaskFile(t, filepath.Join(draft, path), "worker")
		if err := out.Flush(); err == nil || !strings.Contains(err.Error(), "also changed") {
			t.Fatalf("expected conflict, got %v", err)
		}
		for dir, want := range map[string]string{host: "concurrent", draft: "worker"} {
			if got, err := os.ReadFile(filepath.Join(dir, path)); err != nil || string(got) != want {
				t.Fatalf("retained %q: %v", got, err)
			}
		}
	}
}
