package loop

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/tasks"
)

func TestRunRetention(t *testing.T) {
	repo := t.TempDir()
	dir := filepath.Join(repo, ".agent", "runs")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path, body string, age time.Duration) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-age)
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
	}
	runs := map[string]string{}
	for i, kind := range []string{"unused", "finished", "mentioned", "broken", "newest"} {
		id := fmt.Sprintf("%016x", i+1)
		runs[kind] = id
		row := fmt.Sprintf(`{"run":%q,"stage":"work"`, id)
		if kind == "finished" {
			row += `,"finished":["task-a"]`
		}
		if kind == "broken" {
			row = "{"
		}
		age := time.Duration(72-i) * time.Hour
		write(filepath.Join(dir, id+".jsonl"), row+"}\n", age)
		write(filepath.Join(dir, id+".peers.jsonl"), fmt.Sprintf("{\"run\":%q,\"role\":\"review\"}\n", id), age)
	}
	task := filepath.Join(repo, ".agent", "tasks", tasks.StateDone, "task-a")
	if err := os.MkdirAll(task, 0700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(task, "task.md"), "# A\n", 0)
	write(filepath.Join(task, "log.md"), ".agent/runs/"+runs["mentioned"]+".jsonl", 0)
	refs, err := tasks.RetainedReferences(t.Context(), []string{repo}, nil)
	if err != nil {
		t.Fatal(err)
	}
	check := func(after bool) {
		for kind, id := range runs {
			for _, suffix := range []string{".jsonl", ".peers.jsonl"} {
				if _, err := os.Stat(filepath.Join(dir, id+suffix)); os.IsNotExist(err) != (after && kind == "unused") {
					t.Errorf("%s%s after=%v: %v", kind, suffix, after, err)
				}
			}
		}
	}
	release, err := tasks.HoldLoopRun(repo)
	if err != nil {
		t.Fatal(err)
	}
	pruneRuns(t.Context(), repo, refs, 1)
	check(false)
	if err := release(); err != nil {
		t.Fatal(err)
	}
	pruneRuns(t.Context(), repo, refs, 1)
	check(true)
}
