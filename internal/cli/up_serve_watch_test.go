package cli

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

// serveChildScript stands in for the coop binary a watch runs: `build` logs and exits with
// $BUILD_EXIT, anything else runs the test's server script.
const serveChildScript = `case "$1" in build) echo "build $*" >> "$LOG"; exit "${BUILD_EXIT:-0}";; esac
`

// The test can interrupt the server as soon as it sees this line. Publish it
// only after the server has installed its signal handlers.
const serveStarted = `echo "start $*" >> "$LOG"
`

// sleeper is a dev server that runs until a signal, and logs which one stopped it.
const sleeper = `trap 'echo "stop TERM" >> "$LOG"; exit 143' TERM
trap 'echo "stop INT" >> "$LOG"; exit 130' INT
` + serveStarted + `while :; do sleep 0.02; done
`

// watchHarness is a supervisor over a project folder, with a shell script for its children and
// delays short enough for a test.
type watchHarness struct {
	t    *testing.T
	w    *serveWatch
	repo string
	log  string
	done chan int
}

func newWatchHarness(t *testing.T, egress, body string, env ...string) *watchHarness {
	t.Helper()
	repo := serveProject(t, "box:\n  egress: "+egress+"\nserve:\n  command: dev --port 1\n  watch: [config/*.json]\n", false)
	if err := os.MkdirAll(filepath.Join(repo, "config", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "config", "a.json"), "{}")
	log := filepath.Join(t.TempDir(), "child.log")
	t.Cleanup(stub(&serveChildCommand, func(args ...string) (*exec.Cmd, error) {
		cmd := exec.Command("/bin/sh", append([]string{"-c", serveChildScript + body, "coop"}, args...)...)
		cmd.Env = append(append(os.Environ(), "LOG="+log), env...)
		return cmd, nil
	}))
	t.Cleanup(stub(&serveWatchInterval, 10*time.Millisecond))
	t.Cleanup(stub(&serveBackoffFirst, 20*time.Millisecond))
	t.Cleanup(stub(&serveBackoffCap, 80*time.Millisecond))
	p, err := project.Load(repo)
	if err != nil {
		t.Fatal(err)
	}
	h := &watchHarness{t: t, repo: repo, log: log, done: make(chan int, 1)}
	h.w = &serveWatch{a: &app{cfg: &config.Config{RepoOverride: repo}}, repo: repo, p: p, argv: []string{"dev", "--port", "1"},
		open: egress == "open", signals: make(chan os.Signal, 1), nextPoll: serveWatchInterval}
	return h
}

func writeFile(t *testing.T, name, body string) {
	t.Helper()
	// Publish one complete edit. The watcher can poll between truncation and write.
	if err := config.WriteFileAtomicMode(name, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// run starts the supervisor. The test ends it with interrupt.
func (h *watchHarness) run() {
	h.w.inputs = h.w.read()
	go func() {
		code, _ := h.w.run()
		h.done <- code
	}()
}

// interrupt is a Ctrl-C: it returns the watch's exit status.
func (h *watchHarness) interrupt() int {
	h.t.Helper()
	h.w.signals <- os.Interrupt
	select {
	case code := <-h.done:
		return code
	case <-time.After(10 * time.Second):
		h.t.Fatal("the watch did not end after Ctrl-C")
		return -1
	}
}

func (h *watchHarness) lines() []string {
	data, _ := os.ReadFile(h.log)
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func (h *watchHarness) count(prefix string) int {
	n := 0
	for _, line := range h.lines() {
		if strings.HasPrefix(line, prefix) {
			n++
		}
	}
	return n
}

// A dev server that keeps crashing is started again after a delay that doubles up to the cap, and
// each start is `coop run -- <serve.command>`.
func TestServeWatchRestartsACrashAfterAGrowingDelay(t *testing.T) {
	h := newWatchHarness(t, "filtered", serveStarted+"exit 3\n")
	var code int
	out := captureTerminal(t, func() {
		h.run()
		wait.For(t, "five starts", func() bool { return h.count("start") >= 5 })
		code = h.interrupt()
	})
	if code != 130 {
		t.Errorf("status after Ctrl-C = %d, want 130", code)
	}
	if got := h.lines()[0]; got != "start run -- dev --port 1" {
		t.Errorf("first child = %q, want coop run -- serve.command", got)
	}
	for _, want := range []string{"exited with status 3; restarting it in 20ms.", "in 40ms.", "in 80ms.\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "in 160ms") {
		t.Errorf("the delay passed its cap:\n%s", out)
	}
}

// A watch's child is told that it runs the dev server, whatever serve.command says by then, so its box
// gets the project's stable host ports; a build child is not.
func TestServeWatchTellsItsChildItIsTheDevServer(t *testing.T) {
	h := newWatchHarness(t, "filtered", `echo "start $`+serveRunEnv+`" >> "$LOG"; exit 0`)
	captureTerminal(t, func() {
		h.run()
		wait.For(t, "the start", func() bool { return h.count("start") == 1 })
		h.interrupt()
	})
	if got := h.lines()[0]; got != "start 1" {
		t.Errorf("the child read %q, want start 1", got)
	}
}

// A change to a file serve.watch matches stops the dev server with SIGTERM and starts it again. A
// change no glob matches does not, and Ctrl-C reaches the dev server as SIGINT and starts nothing.
func TestServeWatchRestartsOnAWatchedChange(t *testing.T) {
	h := newWatchHarness(t, "filtered", sleeper)
	var code int
	out := captureTerminal(t, func() {
		h.run()
		wait.For(t, "the first start", func() bool { return h.count("start") == 1 })
		writeFile(t, filepath.Join(h.repo, "config", "sub", "b.json"), "{}")
		writeFile(t, filepath.Join(h.repo, "config", "a.txt"), "x")
		time.Sleep(150 * time.Millisecond)
		if n := h.count("start"); n != 1 {
			t.Errorf("an unwatched change restarted the dev server: %v", h.lines())
		}
		writeFile(t, filepath.Join(h.repo, "config", "a.json"), `{"a": 1}`)
		wait.For(t, "a restart", func() bool { return h.count("start") == 2 })
		code = h.interrupt()
	})
	if code != 130 {
		t.Errorf("status after Ctrl-C = %d, want 130", code)
	}
	want := []string{"start run -- dev --port 1", "stop TERM", "start run -- dev --port 1", "stop INT"}
	if got := h.lines(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("children = %q, want %q", got, want)
	}
	if !strings.Contains(out, "config/a.json changed; restarting the dev server.") {
		t.Errorf("output does not name the change:\n%s", out)
	}
}

// A dev server that exits 0, or that something stopped with a signal, did not crash: it starts again
// on the next watched change, not after a delay.
func TestServeWatchWaitsAfterAnExitThatIsNoCrash(t *testing.T) {
	for _, tc := range []struct{ body, says string }{
		{"exit 0\n", "The dev server exited with status 0; it starts again on the next watched change."},
		{"exit 143\n", "The dev server was stopped (status 143); it starts again on the next watched change."},
	} {
		h := newWatchHarness(t, "filtered", serveStarted+tc.body)
		out := captureTerminal(t, func() {
			h.run()
			wait.For(t, "the first start", func() bool { return h.count("start") == 1 })
			time.Sleep(150 * time.Millisecond)
			if n := h.count("start"); n != 1 {
				t.Errorf("%q: started again without a change: %v", tc.body, h.lines())
			}
			writeFile(t, filepath.Join(h.repo, "config", "a.json"), `{"a": 1}`)
			wait.For(t, "a start after the change", func() bool { return h.count("start") == 2 })
			h.interrupt()
		})
		if !strings.Contains(out, tc.says) {
			t.Errorf("%q: output lacks %q:\n%s", tc.body, tc.says, out)
		}
	}
}

// A dev server that ignores SIGTERM is killed after the grace coop stop gives a box.
func TestServeWatchKillsADevServerThatDoesNotStop(t *testing.T) {
	t.Cleanup(stub(&stopGrace, 100*time.Millisecond))
	h := newWatchHarness(t, "filtered", "trap '' TERM\n"+serveStarted+"while :; do sleep 0.02; done\n")
	out := captureTerminal(t, func() {
		h.run()
		wait.For(t, "the first start", func() bool { return h.count("start") == 1 })
		writeFile(t, filepath.Join(h.repo, "config", "a.json"), `{"a": 1}`)
		wait.For(t, "a restart", func() bool { return h.count("start") == 2 })
		h.interrupt()
	})
	if !strings.Contains(out, "The dev server did not stop within 100ms; killing it.") {
		t.Errorf("output does not say the dev server was killed:\n%s", out)
	}
}

// In an open project a change to the build inputs rebuilds the box, as coop build --egress open
// does, before the dev server starts again. A filtered project's launch takes only a build a person
// approved, so there the restart alone applies it.
func TestServeWatchRebuildsAnOpenBoxOnly(t *testing.T) {
	for _, egress := range []string{"open", "filtered"} {
		h := newWatchHarness(t, egress, sleeper)
		h.w.open = egress == "open"
		writeFile(t, filepath.Join(h.repo, ".tool-versions"), "nodejs 24.0.0\n")
		captureTerminal(t, func() {
			// The services coop up starts are another test's: this project has none, which is no refusal.
			h.run()
			wait.For(t, "the first start", func() bool { return h.count("start") == 1 })
			writeFile(t, filepath.Join(h.repo, ".tool-versions"), "nodejs 24.1.0\n")
			wait.For(t, "a restart", func() bool { return h.count("start") == 2 })
			h.interrupt()
		})
		want := "start run -- dev --port 1|stop TERM|start run -- dev --port 1|stop INT"
		if egress == "open" {
			want = "start run -- dev --port 1|stop TERM|build build --egress open|start run -- dev --port 1|stop INT"
		}
		if got := strings.Join(h.lines(), "|"); got != want {
			t.Errorf("%s: children = %q, want %q", egress, got, want)
		}
	}
}

// A failed rebuild leaves the dev server stopped until the next change, which tries the build again.
func TestServeWatchWaitsAfterAFailedBuild(t *testing.T) {
	h := newWatchHarness(t, "open", sleeper, "BUILD_EXIT=1")
	writeFile(t, filepath.Join(h.repo, ".tool-versions"), "nodejs 24.0.0\n")
	out := captureTerminal(t, func() {
		h.run()
		wait.For(t, "the first start", func() bool { return h.count("start") == 1 })
		writeFile(t, filepath.Join(h.repo, ".tool-versions"), "nodejs 24.1.0\n")
		wait.For(t, "a build", func() bool { return h.count("build") == 1 })
		time.Sleep(150 * time.Millisecond)
		if n := h.count("start"); n != 1 {
			t.Errorf("the dev server started on a box that failed to build: %v", h.lines())
		}
		writeFile(t, filepath.Join(h.repo, "config", "a.json"), `{"a": 1}`)
		wait.For(t, "a second build", func() bool { return h.count("build") == 2 })
		h.interrupt()
	})
	if !strings.Contains(out, "The box was not rebuilt; it is rebuilt on the next watched change.") {
		t.Errorf("output does not say the build failed:\n%s", out)
	}
}

// In an open project a change to the Compose file starts the services again, as coop up does,
// before the dev server starts again. A filtered box starts its own services, so there the restart
// alone applies the change.
func TestServeWatchStartsOpenServicesAgainOnAComposeChange(t *testing.T) {
	for _, egress := range []string{"open", "filtered"} {
		h := newWatchHarness(t, egress, sleeper)
		compose := filepath.Join(h.repo, ".agent", "compose.yml")
		writeFile(t, compose, "services:\n  app:\n    image: alpine\n")
		runtimeLog := filepath.Join(t.TempDir(), "runtime.log")
		h.w.a = &app{cfg: &config.Config{RepoOverride: h.repo}, rt: composeShim{services: []string{"app"}, log: runtimeLog}.build(t), rtSet: true}
		ups := func() int {
			data, _ := os.ReadFile(runtimeLog)
			return strings.Count(string(data), " up ")
		}
		want := map[string][2]int{"open": {1, 2}, "filtered": {0, 0}}[egress]
		out := captureTerminal(t, func() {
			h.run()
			wait.For(t, "the first start", func() bool { return h.count("start") == 1 })
			if ups() != want[0] {
				t.Errorf("%s: the services started %d times before the dev server, want %d", egress, ups(), want[0])
			}
			writeFile(t, compose, "services:\n  app:\n    image: alpine\n    environment: [A=1]\n")
			wait.For(t, "a restart", func() bool { return h.count("start") == 2 })
			h.interrupt()
		})
		if ups() != want[1] {
			t.Errorf("%s: the services started %d times, want %d", egress, ups(), want[1])
		}
		if !strings.Contains(out, ".agent/compose.yml changed; restarting the dev server.") {
			t.Errorf("%s: output does not name the change:\n%s", egress, out)
		}
	}
}

// A run that lasted serveStableRun starts the delay over: its crash is not part of the earlier ones.
func TestServeWatchStartsTheDelayOverAfterAStableRun(t *testing.T) {
	t.Cleanup(stub(&serveStableRun, 150*time.Millisecond))
	h := newWatchHarness(t, "filtered", serveStarted+`[ "$(grep -c start "$LOG")" = 3 ] && sleep 0.3
exit 3
`)
	out := captureTerminal(t, func() {
		h.run()
		wait.For(t, "four starts", func() bool { return h.count("start") >= 4 })
		h.interrupt()
	})
	var delays []string
	for _, line := range strings.Split(out, "\n") {
		if _, delay, ok := strings.Cut(line, "restarting it in "); ok {
			delays = append(delays, delay)
		}
	}
	if len(delays) < 3 || strings.Join(delays[:3], " ") != "20ms. 40ms. 20ms." {
		t.Errorf("delays = %q, want 20ms, 40ms, then 20ms again after the long run:\n%s", delays, out)
	}
}

func TestNextServeBackoffDoublesToTheCap(t *testing.T) {
	t.Cleanup(stub(&serveBackoffFirst, time.Second))
	t.Cleanup(stub(&serveBackoffCap, 30*time.Second))
	var got []time.Duration
	for d := time.Duration(0); len(got) < 7; {
		d = nextServeBackoff(d)
		got = append(got, d)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("delays = %v, want %v", got, want)
		}
	}
}

// serve.watch stamps only regular files its globs match, below folders reached without a link, and
// never inside .git; a glob without ** does not descend past its depth.
func TestWatchedFilesFollowNoLinkAndStayInTheGlob(t *testing.T) {
	repo, outside := t.TempDir(), t.TempDir()
	for _, dir := range []string{"config/sub", ".git", "deep/a/b"} {
		if err := os.MkdirAll(filepath.Join(repo, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"config/a.json", "config/sub/b.json", ".git/c.json", "deep/a/b/d.json", "e.env", "config/f.txt"} {
		writeFile(t, filepath.Join(repo, name), "{}")
	}
	if err := os.MkdirAll(filepath.Join(outside, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(outside, "secret.json"), "{}")
	writeFile(t, filepath.Join(outside, "x", "secret.json"), "{}")
	if err := os.Symlink(outside, filepath.Join(repo, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.json"), filepath.Join(repo, "config", "link.json")); err != nil {
		t.Fatal(err)
	}
	files, capped := watchedFiles(repo, []string{"config/*.json", "**/d.json", "e.env", "linked/*.json", "linked/x/*.json", "**/c.json"})
	got := strings.Join(slices.Sorted(maps.Keys(files)), " ")
	if want := "config/a.json deep/a/b/d.json e.env"; got != want || capped {
		t.Errorf("watched = %s (capped %v), want %s", got, capped, want)
	}
}

// One poll visits a bounded number of files and folders, and reports that it stopped there.
func TestWatchedFilesStopAtTheLimit(t *testing.T) {
	t.Cleanup(stub(&serveWatchFileLimit, 5))
	repo := t.TempDir()
	for i := range 10 {
		writeFile(t, filepath.Join(repo, string(rune('a'+i))+".json"), "{}")
	}
	files, capped := watchedFiles(repo, []string{"*.json"})
	if !capped || len(files) >= 5 {
		t.Errorf("watched %d files, capped %v; want fewer than 5 and capped", len(files), capped)
	}
	// Folders deeper than the glob reaches are not visited, so they spend none of the limit.
	repo = t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "config", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "config", "a.json"), "{}")
	for i := range 10 {
		writeFile(t, filepath.Join(repo, "config", "sub", string(rune('a'+i))+".json"), "{}")
	}
	if files, capped := watchedFiles(repo, []string{"config/*.json"}); capped || len(files) != 1 {
		t.Errorf("config/*.json watched %d files, capped %v; want config/a.json alone", len(files), capped)
	}
}

// A change names the first difference, the Compose file and the build before any watched file, and a
// file name an agent chose reaches the terminal inert.
func TestServeChangeNamesWhatChanged(t *testing.T) {
	base := serveInputs{build: "b", compose: "c", watched: map[string]string{"config/a.json": "1"}}
	for _, tc := range []struct {
		name            string
		now             serveInputs
		what            string
		services, build bool
	}{
		{"nothing", base, "", false, false},
		{"compose", serveInputs{build: "b2", compose: "c2", watched: base.watched}, ".agent/compose.yml changed", true, true},
		{"build", serveInputs{build: "b2", compose: "c", watched: base.watched}, "The box's build files changed", false, true},
		{"edited", serveInputs{build: "b", compose: "c", watched: map[string]string{"config/a.json": "2"}}, "config/a.json changed", false, false},
		{"removed", serveInputs{build: "b", compose: "c", watched: map[string]string{}}, "config/a.json changed", false, false},
		{"control", serveInputs{build: "b", compose: "c", watched: map[string]string{"config/a.json": "1", "config/\x1b[2Jx.json": "1"}}, "config/", false, false},
	} {
		got := base.changeTo(tc.now, ".agent/compose.yml")
		if !strings.HasPrefix(got.what, tc.what) || tc.what == "" && got.what != "" || got.services != tc.services || got.build != tc.build {
			t.Errorf("%s: change = %+v, want %q services=%v build=%v", tc.name, got, tc.what, tc.services, tc.build)
		}
		if strings.Contains(got.what, "\x1b") {
			t.Errorf("%s: change prints a raw escape: %q", tc.name, got.what)
		}
	}
}

// --watch restarts the dev server --serve starts, so alone it is refused, as a usage error.
func TestUpWatchNeedsServe(t *testing.T) {
	a := &app{cfg: &config.Config{RepoOverride: t.TempDir()}}
	code, err := a.cmdUp([]string{"--watch"})
	if code != 2 || err == nil || !strings.Contains(err.Error(), `Option "--watch" needs "--serve" in "coop up"`) {
		t.Errorf("coop up --watch = (%d, %v), want 2 and the --serve refusal", code, err)
	}
}

// A watch whose launches would all refuse for want of a network approval says so once and starts
// nothing.
func TestUpServeWatchRefusesAPendingApproval(t *testing.T) {
	repo := serveProject(t, "box:\n  egress: filtered\n  egress_rules:\n    - to: {domain: example.com}\n      protocol: tls\n      ports: [443]\n"+devServer, false)
	started := false
	t.Cleanup(stub(&serveChildCommand, func(args ...string) (*exec.Cmd, error) {
		started = true
		return exec.Command("/bin/true"), nil
	}))
	a := &app{cfg: &config.Config{RepoOverride: repo}, rt: composeShim{}.build(t), rtSet: true}
	var code int
	out := captureTerminal(t, func() { code, _ = a.cmdUp([]string{"--serve", "--watch"}) })
	if code != 1 || started || !strings.Contains(out, "The network rules are waiting for approval") || !strings.Contains(out, "Run coop approve, then run coop up --serve --watch again.") {
		t.Errorf("coop up --serve --watch with rules waiting = %d, started %v:\n%s", code, started, out)
	}
}
