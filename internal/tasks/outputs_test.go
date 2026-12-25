package tasks

import (
	"errors"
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

func TestSessionOutputsRequireTheSameClaim(t *testing.T) {
	root := t.TempDir()
	task := taskForLease(t, root, StateInProgress, "work")
	actor, err := SessionClaimActor("editor", os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	claim := func() {
		t.Helper()
		if _, err := ClaimSessionTask(root, mustTask(t, root, task.ID), actor); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	prepare := func() (string, func(string) error, error) { return dir, nil, nil }
	if _, err := PrepareSessionOutputs(root, task.ID, actor, prepare); err == nil {
		t.Fatal("unclaimed task opened")
	}
	claim()
	out, err := PrepareSessionOutputs(root, task.ID, actor, prepare)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	claim()
	file := filepath.Join("artifacts", "proof.txt")
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("first")
	if err := out.Flush(false); err != nil {
		t.Fatal(err)
	}
	if err := ReleaseSessionTask(root, mustTask(t, root, task.ID), actor); err != nil {
		t.Fatal(err)
	}
	claim()
	write("previous claim")
	if err := out.Flush(false); err == nil {
		t.Fatal("old claim wrote to a new assignment")
	}
	if got, err := os.ReadFile(filepath.Join(task.Dir, file)); err != nil || string(got) != "first" {
		t.Fatalf("saved %q: %v", got, err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	if err := out.Flush(true); err == nil {
		t.Fatal("closed output still accepted")
	}
}

func TestSessionOutputsPinThePrivateSlot(t *testing.T) {
	root := t.TempDir()
	task := taskForLease(t, root, StateInProgress, "work")
	actor, err := SessionClaimActor("editor", os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ClaimSessionTask(root, task, actor); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "slot")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	out, err := PrepareSessionOutputs(root, task.ID, actor, func() (string, func(string) error, error) { return dir, nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := out.Flush(false); err == nil {
		t.Fatal("replacement slot accepted")
	}
}

func TestTaskOutputsDisplacedEditorSave(t *testing.T) {
	for _, action := range []string{"edit", "delete", "second save", "second deletion", "retired", "retired creation", "open descriptor"} {
		t.Run(action, func(t *testing.T) {
			lease, host := outputAssignment(t)
			draft := t.TempDir()
			const path = "artifacts/file"
			dst := filepath.Join(host, path)
			if action != "retired creation" {
				for _, dir := range []string{host, draft} {
					writeTaskFile(t, filepath.Join(dir, path), "original")
				}
			}
			out, err := lease.PrepareOutputs(draft, nil)
			if err != nil {
				t.Fatal(err)
			}
			if action == "delete" {
				if err := os.Remove(filepath.Join(draft, path)); err != nil {
					t.Fatal(err)
				}
			} else {
				writeTaskFile(t, filepath.Join(draft, path), "worker")
			}
			source, err := os.OpenRoot(draft)
			if err != nil {
				t.Fatal(err)
			}
			defer source.Close()
			next, err := outputVersions(source)
			if err != nil {
				t.Fatal(err)
			}
			// Save after the final host read and assignment validation.
			save := func(body string) error {
				tmp := filepath.Join(host, "editor")
				writeTaskFile(t, tmp, body)
				return os.Rename(tmp, dst)
			}
			var opened *os.File
			if action == "open descriptor" {
				opened, err = os.OpenFile(dst, os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer opened.Close()
			}
			calls := 0
			check := out.verify
			out.verify = func() error {
				if err := check(); err != nil {
					return err
				}
				calls++
				switch action {
				case "open descriptor":
					if calls == 2 {
						if err := opened.Truncate(0); err != nil {
							return err
						}
						_, err := opened.WriteString("owner")
						return err
					}
					return nil
				case "retired", "retired creation":
					if calls > 1 {
						return os.ErrClosed
					}
					return nil
				case "second save", "second deletion":
					if calls == 2 {
						if action == "second deletion" {
							return errors.Join(os.ErrClosed, os.Remove(dst))
						}
						return errors.Join(os.ErrClosed, save("second"))
					}
					return nil
				default:
					return save("owner")
				}
			}
			err = out.publish(source, path, next[path])
			if err == nil || !strings.Contains(err.Error(), "also changed") && !errors.Is(err, os.ErrClosed) {
				t.Fatalf("expected conflict: %v", err)
			}
			want := "owner"
			switch action {
			case "retired":
				want = "original"
			case "second save", "second deletion":
				want = "second"
				held, globErr := filepath.Glob(filepath.Join(filepath.Dir(dst), ".file-*"))
				if globErr != nil || len(held) != 1 || !strings.Contains(err.Error(), filepath.Base(held[0])) {
					t.Fatalf("missing recovery path: %v, %v, %v", held, globErr, err)
				}
				if data, err := os.ReadFile(held[0]); err != nil || string(data) != "original" {
					t.Fatalf("previous file: %q, %v", data, err)
				}
			}
			data, err := os.ReadFile(dst)
			if action == "second deletion" || action == "retired creation" {
				if !os.IsNotExist(err) {
					t.Fatalf("recreated a deleted file: %q, %v", data, err)
				}
			} else if err != nil || string(data) != want {
				t.Fatalf("editor save: %q, %v", data, err)
			}
			data, err = os.ReadFile(filepath.Join(draft, path))
			if action == "delete" && !os.IsNotExist(err) || action == "edit" && (err != nil || string(data) != "worker") {
				t.Fatalf("worker edit: %q, %v", data, err)
			}
		})
	}
}
