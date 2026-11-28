package scaffold

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// gnuDate is a GNU date on this machine, one whose -d reads a time, or "" when there is none.
func gnuDate() string {
	for _, name := range []string{"date", "gdate"} {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		if out, err := exec.Command(path, "-d", "@0", "+%s").Output(); err == nil && strings.TrimSpace(string(out)) == "0" {
			return path
		}
	}
	return ""
}

func TestSweepQueueGuard(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	hookBytes, err := templates.ReadFile("templates/skills/sweep/queue-guard.sh")
	if err != nil {
		t.Fatal(err)
	}
	skill, err := templates.ReadFile("templates/skills/sweep/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.SplitN(string(skill), "---", 3)
	if len(parts) != 3 {
		t.Fatal("sweep SKILL.md has no YAML frontmatter")
	}
	var frontmatter struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Type    string `yaml:"type"`
				Command string `yaml:"command"`
			} `yaml:"hooks"`
		} `yaml:"hooks"`
	}
	if err := yaml.Unmarshal([]byte(parts[1]), &frontmatter); err != nil {
		t.Fatalf("parse sweep frontmatter: %v", err)
	}
	stop := frontmatter.Hooks["Stop"]
	if len(stop) != 1 || len(stop[0].Hooks) != 1 || stop[0].Hooks[0].Type != "command" ||
		stop[0].Hooks[0].Command != `bash "$CLAUDE_PROJECT_DIR/.agent/skills/sweep/queue-guard.sh"` {
		t.Fatalf("sweep Stop hook is not the scoped queue guard: %+v", stop)
	}
	// Everything below proves the EMBEDDED template, while the Stop hook just asserted runs the
	// canonical copy in this repo's own .agent/skills — so unless the two are byte-identical, this
	// test is proving a guard that does not run. TestSkillsTemplatesMatchCanonical holds the whole
	// skills tree to that; the guard's own precondition is checked here, where it is the reason.
	canonical, err := os.ReadFile(filepath.Join("..", "..", ".agent", "skills", "sweep", "queue-guard.sh"))
	if err != nil {
		t.Fatalf("read the canonical queue guard the Stop hook runs: %v", err)
	}
	if !bytes.Equal(canonical, hookBytes) {
		t.Fatal(".agent/skills/sweep/queue-guard.sh and internal/scaffold/templates/skills/sweep/queue-guard.sh " +
			"have drifted: the copy this test exercises is not the copy the sweep runs. Sync them (the " +
			"template is the source), then re-run")
	}
	proj := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(proj, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("queue-guard.sh", string(hookBytes))
	rootQueue := filepath.Join(proj, ".agent", "tasks")
	serviceQueue := filepath.Join(proj, "service", ".agent", "tasks")
	for _, queue := range []string{rootQueue, serviceQueue} {
		if err := os.MkdirAll(queue, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	called := filepath.Join(proj, "coop-called")
	write(filepath.Join("bin", "coop"), "#!/bin/bash\nprintf called > \"$COOP_CALLED\"\n[ \"$1\" = tasks ] && [ \"$2\" = queues ] || exit 1\n"+
		"case \"$3\" in\n--held) printf '%s' \"$COOP_HELD\" ;;\n--waiting) printf '%s' \"$COOP_WAITING\" ;;\n*) printf '%s\\n' \"$COOP_QUEUES\" ;;\nesac\n")

	toolBin := filepath.Join(proj, "tools")
	if err := os.MkdirAll(toolBin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"find"} {
		src, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("%s not available", tool)
		}
		if err := os.Symlink(src, filepath.Join(toolBin, tool)); err != nil {
			t.Fatal(err)
		}
	}

	held, waiting := "", ""
	run := func(t *testing.T, path, queues string) (int, string) {
		t.Helper()
		cmd := exec.Command("bash", filepath.Join(proj, "queue-guard.sh"))
		cmd.Env = append(os.Environ(), "CLAUDE_PROJECT_DIR="+proj, "PATH="+path,
			"COOP_CALLED="+called, "COOP_QUEUES="+queues, "COOP_HELD="+held, "COOP_WAITING="+waiting)
		cmd.Stdin = strings.NewReader(`{"stop_hook_active":true}`)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return ee.ExitCode(), stderr.String()
			}
			t.Fatalf("hook run: %v", err)
		}
		return 0, stderr.String()
	}
	hostPath := filepath.Join(proj, "bin") + string(os.PathListSeparator) + toolBin
	configured := rootQueue + "\n" + serviceQueue
	write(filepath.Join("unconfigured", ".agent", "tasks", "00_todo", "must-ignore", "task.md"), "id: ignored\n")

	for _, tc := range []struct {
		name, queue, state string
	}{
		{"host todo", rootQueue, "00_todo"},
		{"host in progress", serviceQueue, "10_in_progress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(tc.queue, tc.state, strings.ReplaceAll(tc.name, " ", "-"), "task.md")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("id: x\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if code, stderr := run(t, hostPath, configured); code != 2 || !strings.Contains(stderr, "1 actionable task(s)") {
				t.Errorf("exit=%d stderr=%q, want aggregate hold", code, stderr)
			}
			if _, err := os.Stat(called); err != nil {
				t.Errorf("host queue resolver was not invoked: %v", err)
			}
			if err := os.RemoveAll(filepath.Dir(filepath.Dir(path))); err != nil {
				t.Fatal(err)
			}
		})
	}

	// A fork's assignment and a running loop's lease stay in 10_in_progress/, but the sweep can neither
	// finish nor block them: coop lists them as held, and the guard leaves them alone.
	t.Run("held in progress tasks", func(t *testing.T) {
		forkOwned := filepath.Join(rootQueue, "10_in_progress", "fork-assigned")
		leased := filepath.Join(serviceQueue, "10_in_progress", "loop-leased")
		free := filepath.Join(rootQueue, "10_in_progress", "unowned")
		for _, dir := range []string{forkOwned, leased, free} {
			write(filepath.Join(strings.TrimPrefix(dir, proj+string(filepath.Separator)), "task.md"), "id: x\n")
		}
		held = forkOwned + "\n" + leased + "\n"
		defer func() { held = "" }()
		if code, stderr := run(t, hostPath, configured); code != 2 || !strings.Contains(stderr, "1 actionable task(s)") ||
			!strings.Contains(stderr, "2 in progress that a fork, a running loop or another live agent holds") {
			t.Errorf("exit=%d stderr=%q, want only the unowned task to hold the sweep", code, stderr)
		}
		if err := os.RemoveAll(free); err != nil {
			t.Fatal(err)
		}
		if code, stderr := run(t, hostPath, configured); code != 0 {
			t.Errorf("only held tasks left: exit=%d stderr=%q, want release", code, stderr)
		}
		for _, dir := range []string{forkOwned, leased} {
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		}
	})

	// A todo task that waits for another task or for its not_before time stays in 00_todo/, but the
	// sweep has nothing to finish in it: coop lists it as waiting, and the guard leaves it alone.
	// The list is about todo tasks only, so it never excuses a task in progress.
	t.Run("waiting todo tasks", func(t *testing.T) {
		notDue := filepath.Join(rootQueue, "00_todo", "not-due")
		ready := filepath.Join(serviceQueue, "00_todo", "ready")
		started := filepath.Join(serviceQueue, "10_in_progress", "started")
		for _, dir := range []string{notDue, ready, started} {
			write(filepath.Join(strings.TrimPrefix(dir, proj+string(filepath.Separator)), "task.md"), "id: x\n")
		}
		waiting = notDue + "\n" + started + "\n"
		defer func() { waiting = "" }()
		if code, stderr := run(t, hostPath, configured); code != 2 || !strings.Contains(stderr, "2 actionable task(s)") ||
			!strings.Contains(stderr, "(1 in todo that cannot start yet were left alone.)") {
			t.Errorf("exit=%d stderr=%q, want the ready and the started task to hold the sweep", code, stderr)
		}
		for _, dir := range []string{ready, started} {
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		}
		if code, stderr := run(t, hostPath, configured); code != 0 || stderr != "" {
			t.Errorf("only a waiting task left: exit=%d stderr=%q, want release", code, stderr)
		}
		waiting = ""
		if code, stderr := run(t, hostPath, configured); code != 2 || !strings.Contains(stderr, "1 actionable task(s)") {
			t.Errorf("the same task once it no longer waits: exit=%d stderr=%q, want hold", code, stderr)
		}
		if err := os.RemoveAll(notDue); err != nil {
			t.Fatal(err)
		}
	})

	// A box has no coop, and its tasks_claim refuses a todo task before its not_before time, so the
	// guard reads that one wait itself: an RFC 3339 time GNU date reads as still ahead, in the
	// task.md front matter. Every other task counts: a time that has passed, one date cannot read,
	// one Coop would not read as a time, a line outside the front matter, a wait for another task,
	// and a task already in progress. The stub stands in for GNU date on a Mac, whose date has no
	// -d; a real GNU date (Linux, or Homebrew's gdate) runs the same queue when there is one.
	t.Run("no coop reads not_before itself", func(t *testing.T) {
		todo := filepath.Join(".agent", "tasks", "00_todo")
		for id, body := range map[string]string{
			"ahead":        "---\nid: ahead\nnot_before: 2999-06-15T12:00:00Z\n---\n# Ahead\n",
			"ahead-quoted": "---\nnot_before: \"2999-06-15T07:00:00-05:00\"  \n---\n# Ahead, quoted\n",
			"passed":       "---\nnot_before: 2000-01-01T00:00:00Z\n---\n# Passed\n",
			"no-such-day":  "---\nnot_before: 2026-02-30T10:00:00Z\n---\n# No such day\n",
			"words":        "---\nnot_before: next tuesday\n---\n# Words\n",
			"in-the-body":  "# In the body\n\nnot_before: 2999-06-15T12:00:00Z\n",
			"unclosed":     "---\nnot_before: 2999-06-15T12:00:00Z\n# Unclosed\n",
			"after":        "---\nwaits_on: ahead\n---\n# After\n",
		} {
			write(filepath.Join(todo, id, "task.md"), body)
		}
		write(filepath.Join("service", ".agent", "tasks", "10_in_progress", "started", "task.md"), "---\nnot_before: 2999-06-15T12:00:00Z\n---\n# Started\n")
		defer func() {
			for _, dir := range []string{filepath.Join(proj, todo), filepath.Join(serviceQueue, "10_in_progress", "started")} {
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
			}
		}()
		stub := filepath.Join(proj, "date-stub")
		write(filepath.Join("date-stub", "date"), "#!/bin/bash\ncase \"$*\" in\n"+
			"+%s) echo 1796134080 ;;\n"+ // 2026-12-01T14:08:00Z
			"'-d 2999-06-15T12:00:00Z +%s' | '-d 2999-06-15T07:00:00-05:00 +%s' | '-d next tuesday +%s') echo 32486443200 ;;\n"+
			"'-d 2000-01-01T00:00:00Z +%s') echo 946684800 ;;\n"+
			"*) echo \"date: invalid date '$2'\" >&2; exit 1 ;;\nesac\n")
		dates := map[string]string{"stub": stub}
		if gnu := gnuDate(); gnu != "" {
			real := filepath.Join(proj, "gnu-date")
			if err := os.MkdirAll(real, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(gnu, filepath.Join(real, "date")); err != nil {
				t.Fatal(err)
			}
			dates["GNU date"] = real
		} else {
			t.Log("no GNU date here: only the stub reads the times")
		}
		for name, dir := range dates {
			// Counted: passed, no-such-day, words, in-the-body, unclosed, after, started, and the
			// unconfigured queue's task, which only coop's queue list leaves out.
			code, stderr := run(t, dir+string(os.PathListSeparator)+toolBin, "")
			if code != 2 || !strings.HasPrefix(stderr, "8 actionable task(s)") || !strings.Contains(stderr, "(2 in todo that cannot start yet were left alone.)") {
				t.Errorf("%s: exit=%d stderr=%q, want 8 counted and the two times still ahead left alone", name, code, stderr)
			}
		}
		// With no date on PATH, nothing is left alone.
		if code, stderr := run(t, toolBin, ""); code != 2 || !strings.HasPrefix(stderr, "10 actionable task(s)") || strings.Contains(stderr, "left alone") {
			t.Errorf("no date: exit=%d stderr=%q, want every task counted", code, stderr)
		}
	})

	write(filepath.Join(".agent", "tasks", "00_todo", "x", "task.md"), "id: x\n")
	write(filepath.Join("service", ".agent", "tasks", "10_in_progress", "y", "task.md"), "id: y\n")
	if code, stderr := run(t, toolBin, ""); code != 2 || !strings.Contains(stderr, "3 actionable task(s)") {
		t.Errorf("no-coop discovery: exit=%d stderr=%q, want three-task hold", code, stderr)
	}
	if err := os.RemoveAll(filepath.Join(proj, ".agent", "tasks")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(proj, "service", ".agent", "tasks")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(proj, "unconfigured", ".agent", "tasks")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rootQueue, "00_todo", "malformed"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code, stderr := run(t, toolBin, ""); code != 2 || !strings.Contains(stderr, "1 actionable task(s)") {
		t.Errorf("malformed live task folder: exit=%d stderr=%q, want hold", code, stderr)
	}
	if err := os.RemoveAll(rootQueue); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(".agent", "tasks", "50_blocked", "blocked", "task.md"), "id: blocked\n")
	if code, stderr := run(t, toolBin, ""); code != 0 {
		t.Errorf("blocked-only queue: exit=%d stderr=%q, want release", code, stderr)
	}
	if err := os.RemoveAll(filepath.Join(proj, ".agent", "tasks")); err != nil {
		t.Fatal(err)
	}
	if code, stderr := run(t, toolBin, ""); code != 0 {
		t.Errorf("empty queues: exit=%d stderr=%q, want release", code, stderr)
	}

	t.Run("configured discovery failure fails closed", func(t *testing.T) {
		write(filepath.Join("bin", "coop"), "#!/bin/bash\nexit 7\n")
		if code, stderr := run(t, hostPath, configured); code != 2 || !strings.Contains(stderr, "could not discover") {
			t.Errorf("exit=%d stderr=%q, want actionable failure", code, stderr)
		}
	})

	t.Run("count failure fails closed", func(t *testing.T) {
		write(filepath.Join("bin", "coop"), "#!/bin/bash\nprintf '%s\\n' \"$COOP_QUEUES\"\n")
		if err := os.MkdirAll(filepath.Join(rootQueue, "00_todo"), 0o755); err != nil {
			t.Fatal(err)
		}
		failTools := filepath.Join(proj, "fail-tools")
		if err := os.MkdirAll(failTools, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(failTools, "find"), []byte("#!/bin/bash\nexit 9\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(proj, "bin") + string(os.PathListSeparator) + failTools
		if code, stderr := run(t, path, rootQueue); code != 2 || !strings.Contains(stderr, "cannot count") {
			t.Errorf("exit=%d stderr=%q, want count failure", code, stderr)
		}
	})

	t.Run("symlinked queue root fails closed", func(t *testing.T) {
		target := t.TempDir()
		link := filepath.Join(proj, "linked-tasks")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		write(filepath.Join("bin", "coop"), "#!/bin/bash\nprintf '%s\\n' \"$COOP_QUEUES\"\n")
		if code, stderr := run(t, hostPath, link); code != 2 || !strings.Contains(stderr, "symlinked queue root") {
			t.Errorf("exit=%d stderr=%q, want symlink denial", code, stderr)
		}
	})
}
