package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/contextc"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/ui"
)

// `coop up --serve --watch` runs the dev server under a supervisor that restarts it. Each run is a
// child `coop run -- <command>`, the launch coop up --serve uses, in its own process group, as an
// editor session's supervisor runs `coop acp` (cmdACPSupervise). A restart stops the child as coop
// stop stops a box: SIGTERM to its group, so it tears its box down itself, and SIGKILL after
// stopGrace, after which the box's execution record names what to remove. The child reads no
// terminal, so Ctrl-C reaches this supervisor alone, which passes it on and does not restart.
//
// A restart follows a change to the box's build inputs (box.BuildInputsDigest), to the Compose file
// or to a file serve.watch matches, and a crash, after a delay that doubles up to serveBackoffCap. In
// an open project a build-input change first rebuilds the box, as coop build --egress open does, and
// a Compose change starts the services again, as coop up does. A filtered launch builds nothing a
// person did not approve and starts its own services, so there the restart alone applies a change.
// The app's own source is its own watcher's job.

var (
	serveWatchInterval = 2 * time.Second  // between polls, longer when one poll takes long
	serveBackoffFirst  = time.Second      // the delay before the first restart after a crash
	serveBackoffCap    = 30 * time.Second // the longest delay between restarts after crashes
	serveStableRun     = time.Minute      // a run this long starts the delay over
	// serveWatchFileLimit bounds the files and folders one poll of serve.watch visits.
	serveWatchFileLimit = 10000
	// serveChildCommand replaces newServeChild in tests; nil runs this coop binary.
	serveChildCommand func(args ...string) (*exec.Cmd, error)
)

// serveRunEnv tells a watch's coop run child that its command is the dev server, so it gets what the box
// of a plain coop up --serve gets. The command alone cannot: serve.command may change while the watch
// runs.
const serveRunEnv = "COOP_SERVE_RUN"

// serveChildCmd is one child: this coop binary with args, or the test stand-in.
func serveChildCmd(args ...string) (*exec.Cmd, error) {
	if serveChildCommand != nil {
		return serveChildCommand(args...)
	}
	return newServeChild(args...)
}

// newServeChild reexecutes this coop binary as one dev-server child.
func newServeChild(args ...string) (*exec.Cmd, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate the coop binary: %w", err)
	}
	return exec.Command(self, args...), nil
}

type serveWatch struct {
	a        *app
	repo     string
	p        *project.Project
	argv     []string
	open     bool
	answers  *upAnswers // a reviewed start's, for every services start; nil asks at a terminal
	signals  chan os.Signal
	inputs   serveInputs
	nextPoll time.Duration
	capped   bool // the serve.watch limit was reported
}

// upServeWatch runs the dev server until a signal, restarting it as the comment above says. A reviewed
// start's answers cover only the Compose file it reviewed, so after a Compose change its services
// start refuses until the person reviews again.
func (a *app) upServeWatch(repo string, p *project.Project, argv []string, open bool, answers *upAnswers) (int, error) {
	w := &serveWatch{a: a, repo: repo, p: p, argv: argv, open: open, answers: answers, signals: make(chan os.Signal, 1), nextPoll: serveWatchInterval}
	stops := []os.Signal{os.Interrupt, syscall.SIGTERM}
	// Listening for a signal takes it back from being ignored, and a person who started coop under
	// nohup asked for it to outlive its terminal.
	if !signal.Ignored(syscall.SIGHUP) {
		stops = append(stops, syscall.SIGHUP)
	}
	signal.Notify(w.signals, stops...)
	defer signal.Stop(w.signals)
	w.inputs = w.read()
	watched := []string{"the box's build files"}
	if box.ComposeFileAt(repo, p.ComposeRel()) != "" {
		watched = append(watched, p.ComposeRel())
	}
	for _, glob := range p.Serve.Watch {
		watched = append(watched, ui.SafeInline(glob))
	}
	ui.Note("Watching %s", strings.Join(watched, ", "))
	ui.Note("")
	return w.run()
}

func (w *serveWatch) run() (int, error) {
	services, build := w.open, false
	var backoff time.Duration
	// restartFor records what a change asks of the next start, and announces it.
	restartFor := func(change serveChange) {
		ui.Note("")
		ui.Note("%s; restarting the dev server.", change.what)
		ui.Note("")
		services = services || w.open && change.services
		build = build || change.build
		backoff = 0
	}
	// idle waits for a change or a signal; a signal ends the watch with its status.
	idle := func(why string) (int, bool) {
		ui.Note("")
		ui.Note("%s", why)
		ev := w.wait(nil, 0)
		if ev.sig != nil {
			return signalStatus(ev.sig), true
		}
		restartFor(ev.change)
		return 0, false
	}
	for {
		if services {
			if code, err := w.a.upServices(w.repo, w.p, true, w.answers); code != 0 || err != nil {
				printWatchFailure(err)
				if status, done := idle("The services did not start; they start again on the next watched change."); done {
					return status, nil
				}
				continue
			}
			services = false
		}
		if build && w.open {
			status, sig, err := w.runToEnd("build", "--egress", "open")
			if sig != nil {
				return signalStatus(sig), nil
			}
			if err != nil || status != 0 {
				printWatchFailure(err)
				if status, done := idle("The box was not rebuilt; it is rebuilt on the next watched change."); done {
					return status, nil
				}
				continue
			}
			ui.Note("")
		}
		build = false
		devServerHeading(w.p.Serve.Command)
		child, err := w.start(append([]string{"run", "--"}, w.argv...)...)
		if err != nil {
			return 1, err
		}
		ev := w.wait(child, 0)
		switch {
		case ev.sig != nil:
			w.stop(child, ev.sig)
			return signalStatus(ev.sig), nil
		case ev.change.any():
			w.stop(child, syscall.SIGTERM)
			restartFor(ev.change)
			continue
		}
		// The dev server ended by itself.
		status, delay := child.status, time.Duration(0)
		var why string
		switch {
		case status == 0:
			why = "The dev server exited with status 0; it starts again on the next watched change."
		case stoppedStatus(status):
			why = fmt.Sprintf("The dev server was stopped (status %d); it starts again on the next watched change.", status)
		default:
			if time.Since(child.started) >= serveStableRun {
				backoff = 0
			}
			backoff = nextServeBackoff(backoff)
			delay = backoff
			why = fmt.Sprintf("The dev server exited with status %d; restarting it in %s.", status, delay)
		}
		ui.Note("")
		ui.Note("%s", why)
		ev = w.wait(nil, delay)
		if ev.sig != nil {
			return signalStatus(ev.sig), nil
		}
		if ev.change.any() {
			restartFor(ev.change)
		} else {
			ui.Note("")
		}
	}
}

// watchEvent is what ended a wait: a signal, a change, the child's exit or, with none, the delay.
type watchEvent struct {
	sig    os.Signal
	change serveChange
	exited bool
}

// wait returns at the first signal, change to the watched inputs, exit of child (when not nil) or
// the end of delay (when positive). A poll that takes long spaces the next ones out, so a large
// build context costs a tenth of the time at most.
func (w *serveWatch) wait(child *serveChild, delay time.Duration) watchEvent {
	var exited <-chan struct{}
	if child != nil {
		exited = child.done
	}
	var expired <-chan time.Time
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		expired = timer.C
	}
	poll := time.NewTimer(w.nextPoll)
	defer poll.Stop()
	for {
		select {
		case sig := <-w.signals:
			return watchEvent{sig: sig}
		case <-exited:
			select { // a signal that came with the exit is the person's stop, not a crash
			case sig := <-w.signals:
				return watchEvent{sig: sig}
			default:
			}
			return watchEvent{exited: true}
		case <-expired:
			return watchEvent{}
		case <-poll.C:
			started := time.Now()
			now := w.read()
			change := w.inputs.changeTo(now, w.p.ComposeRel())
			w.inputs = now
			w.nextPoll = max(serveWatchInterval, 10*time.Since(started))
			if change.any() {
				return watchEvent{change: change}
			}
			poll.Reset(w.nextPoll)
		}
	}
}

func (w *serveWatch) read() serveInputs {
	in := readServeInputs(w.repo, w.p)
	if in.capped && !w.capped {
		ui.Note("serve.watch matches more than %d files and folders; files past them are not watched.", serveWatchFileLimit)
	}
	w.capped = w.capped || in.capped
	return in
}

// serveChild is one child coop process, in its own process group.
type serveChild struct {
	pid     int
	started time.Time
	done    chan struct{}
	status  int // its exit status, read after done closes
}

// start runs this coop binary with args as a child. Its stdin is /dev/null: the box gets no terminal,
// so a terminal's Ctrl-C reaches only this supervisor.
func (w *serveWatch) start(args ...string) (*serveChild, error) {
	cmd, err := serveChildCmd(args...)
	if err != nil {
		return nil, err
	}
	if args[0] == "run" {
		cmd.Env = append(cmd.Environ(), serveRunEnv+"=1")
	}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start coop %s: %w", args[0], err)
	}
	c := &serveChild{pid: cmd.Process.Pid, started: time.Now(), done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		c.status = waitStatus(cmd.ProcessState)
		close(c.done)
	}()
	return c, nil
}

// runToEnd runs a child to its end, or stops it at a signal, which it returns.
func (w *serveWatch) runToEnd(args ...string) (int, os.Signal, error) {
	c, err := w.start(args...)
	if err != nil {
		return 1, nil, err
	}
	select {
	case sig := <-w.signals:
		w.stop(c, sig)
		return 0, sig, nil
	case <-c.done:
		return c.status, nil, nil
	}
}

// stop ends a child as coop stop ends a box: sig to its process group, then SIGKILL after stopGrace.
// A child killed that way could not remove its box, so the box's execution record names what to
// remove.
func (w *serveWatch) stop(c *serveChild, sig os.Signal) {
	s, ok := sig.(syscall.Signal)
	if !ok {
		s = syscall.SIGTERM
	}
	_ = syscall.Kill(-c.pid, s)
	select {
	case <-c.done:
		return
	case <-time.After(stopGrace):
	}
	ui.Note("The dev server did not stop within %s; killing it.", stopGrace)
	_ = syscall.Kill(-c.pid, syscall.SIGKILL)
	select {
	case <-c.done:
	case <-time.After(stopKillWait):
	}
	observations, _ := forkspace.Executions(w.repo)
	for _, observation := range observations {
		if observation.Record.PID == c.pid && observation.Stale {
			if _, err := w.a.stopBox(w.repo, observation, true); err != nil {
				ui.Note("%s", safeErrorText(err))
			}
		}
	}
}

// printWatchFailure prints a failure the watch keeps going after. A reported one is on screen already.
func printWatchFailure(err error) {
	if err != nil && !errors.Is(err, ui.ErrReported) {
		ui.Error("%s", safeErrorText(err))
	}
}

// nextServeBackoff is the delay before the next restart after a crash: serveBackoffFirst, then
// double the last one, up to serveBackoffCap.
func nextServeBackoff(last time.Duration) time.Duration {
	if last <= 0 {
		return serveBackoffFirst
	}
	return min(2*last, serveBackoffCap)
}

// stoppedStatus is the status coop run gives a box a signal stopped (128 + SIGHUP, SIGINT or SIGTERM),
// as coop stop does: a stop, not a crash, so it is not restarted.
func stoppedStatus(status int) bool {
	return status == 128+int(syscall.SIGHUP) || status == 128+int(syscall.SIGINT) || status == 128+int(syscall.SIGTERM)
}

// signalStatus is the status a shell gives a command sig ended.
func signalStatus(sig os.Signal) int {
	if s, ok := sig.(syscall.Signal); ok {
		return 128 + int(s)
	}
	return 1
}

// waitStatus is a child's exit status, 128 + the signal for one a signal killed.
func waitStatus(state *os.ProcessState) int {
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal())
	}
	return state.ExitCode()
}

// serveInputs is what a restart depends on, as one poll read it.
type serveInputs struct {
	build, compose string
	watched        map[string]string // a serve.watch match's slash path → its size, mode and modification time
	capped         bool
}

// serveChange is what differs between two polls; what names the first difference for the person.
type serveChange struct {
	what            string
	services, build bool
}

func (c serveChange) any() bool { return c.what != "" }

func readServeInputs(repo string, p *project.Project) serveInputs {
	var in serveInputs
	if digest, err := box.BuildInputsDigest(context.Background(), repo); err != nil {
		in.build = "unreadable: " + err.Error()
	} else {
		in.build = digest
	}
	if file := box.ComposeFileAt(repo, p.ComposeRel()); file != "" {
		data, err := os.ReadFile(file)
		sum := sha256.Sum256(data)
		in.compose = hex.EncodeToString(sum[:])
		if err != nil {
			in.compose = "unreadable: " + err.Error()
		}
	}
	in.watched, in.capped = watchedFiles(repo, p.Serve.Watch)
	return in
}

func (old serveInputs) changeTo(now serveInputs, composeRel string) serveChange {
	c := serveChange{services: old.compose != now.compose, build: old.build != now.build}
	switch {
	case c.services:
		c.what = composeRel + " changed"
	case c.build:
		c.what = "The box's build files changed"
	default:
		paths := maps.Collect(maps.All(old.watched))
		maps.Copy(paths, now.watched)
		for _, rel := range slices.Sorted(maps.Keys(paths)) {
			if old.watched[rel] != now.watched[rel] {
				c.what = ui.SafeInline(rel) + " changed"
				break
			}
		}
	}
	return c
}

var errServeWatchCapped = errors.New("serve.watch limit reached")

// watchedFiles stamps every regular file a serve.watch glob matches with its size, mode and
// modification time, which an edit changes. Each glob's walk starts in its literal folder, follows no
// link, skips .git and folders deeper than a glob without ** reaches, and all of them together visit
// at most serveWatchFileLimit entries; capped reports that the walk stopped there.
func watchedFiles(repo string, globs []string) (files map[string]string, capped bool) {
	files = map[string]string{}
	visited := 0
	for _, glob := range globs {
		root, ok := serveWatchRoot(repo, glob)
		if !ok {
			continue
		}
		depth, deep := strings.Count(glob, "/"), strings.Contains(glob, "**")
		err := filepath.WalkDir(root, func(name string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if visited++; visited > serveWatchFileLimit {
				return errServeWatchCapped
			}
			rel, err := filepath.Rel(repo, name)
			if err != nil {
				return nil
			}
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				if d.Name() == ".git" || !deep && rel != "." && strings.Count(rel, "/") >= depth {
					return filepath.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() || !contextc.MatchGlob(glob, rel) {
				return nil
			}
			if info, err := d.Info(); err == nil {
				files[rel] = fmt.Sprintf("%d %s %d", info.Size(), info.Mode(), info.ModTime().UnixNano())
			}
			return nil
		})
		if errors.Is(err, errServeWatchCapped) {
			return files, true
		}
	}
	return files, false
}

// serveWatchRoot is where a glob's walk starts: its segments before the first pattern character,
// below repo. A link among them would lead the walk out of the repo, so such a glob is not watched
// while the link is there.
func serveWatchRoot(repo, glob string) (string, bool) {
	root := repo
	for _, segment := range strings.Split(glob, "/") {
		if strings.ContainsAny(segment, "*?[") {
			break
		}
		root = filepath.Join(root, segment)
		info, err := os.Lstat(root)
		if err != nil {
			break // not there yet: the walk finds nothing until it is
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return "", false
		}
	}
	return root, true
}
