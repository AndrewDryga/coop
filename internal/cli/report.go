package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/prose"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
)

// reportUnreadableCoopignore reports a command refused over a .coopignore coop could not read, and
// returns nil for any other error. Its headline and fix name that .coopignore, not the file being
// edited or checked, because the .coopignore is what to fix. rerun is the command to run afterwards
// and kept, when not empty, says what was left as it was.
func reportUnreadableCoopignore(err error, rerun, kept string) error {
	var unreadable box.UnreadableCoopignore
	if !errors.As(err, &unreadable) {
		return nil
	}
	headline, reason, fix := unreadableCoopignoreBlock(unreadable, rerun)
	actions := []string{fix}
	if kept != "" {
		actions = append(actions, kept)
	}
	return reported(headline, reason, actions...)
}

// unreadableCoopignoreBlock is how every command shows a .coopignore it cannot read. A box can plant
// one, and its folder names, so they are escaped, and removing it comes first in the fix; rerun is
// the command to run afterwards, or "" for "try again".
func unreadableCoopignoreBlock(unreadable box.UnreadableCoopignore, rerun string) (headline, reason, fix string) {
	file := ui.SafeInline(unreadable.File)
	then := "Then try again."
	if rerun != "" {
		then = "Then run " + rerun + " again."
	}
	return "Could not read " + file, sentence(ui.SafeInline(unreadable.Error())),
		fmt.Sprintf("Remove %s if you did not create it; otherwise make it a readable regular file of at most 1 MiB. %s", file, then)
}

// The column-zero twin of ui.Fail/ui.Caution: a command's OWN outcome block, as opposed to a
// result inside a launch section (which ui indents by two). Shape, identical for both marks:
//
//	✗ <headline>
//
//	      <reason>
//
//	  <action>
//
// The headline carries the mark's color and nothing else — a reason painted red is the one line
// a person must be able to read, and colour never carries the only meaning. The reason sits six
// spaces in, the actions two, exactly like ui.Fail one level out.
//
// One renderer for every block in this family so the depths cannot drift between commands. It
// lives here rather than in internal/ui only because internal/ui is being reworked alongside
// this change; fold it in when the shared error renderer lands.

// failBlock prints a failure outcome: red ✗ headline, the concrete reason, then what to do.
func failBlock(headline, reason string, actions ...string) {
	outcomeBlock(ui.Red("✗"), headline, reason, actions)
}

// warnBlock prints a non-fatal outcome the person should still read: amber ⚠, same shape.
func warnBlock(headline, reason string, actions ...string) {
	outcomeBlock(ui.Yellow("⚠"), headline, reason, actions)
}

// outcomeBlock renders one block, line by line through ui so a live view positions each line
// itself. An empty reason or an empty action list simply omits that part, so a bare headline
// stays a single line.
func outcomeBlock(mark, headline, reason string, actions []string) {
	ui.Note("%s %s", mark, headline)
	if reason != "" {
		ui.Note("")
		for _, line := range strings.Split(strings.TrimRight(reason, "\n"), "\n") {
			ui.Note("      %s", line)
		}
	}
	if len(actions) > 0 {
		ui.Note("")
		for _, line := range actions {
			ui.Note("  %s", line)
		}
	}
}

// reported renders a failure block and returns an error the dispatcher recognises as shown, so the
// generic "✗ <err>" line never repeats what the block already said. The error keeps the block, which
// a --json command also prints as data (reportExit).
func reported(headline, reason string, actions ...string) error {
	failBlock(headline, reason, actions...)
	rows := make([][2]string, 0, len(actions))
	for _, action := range actions {
		rows = append(rows, [2]string{"", action})
	}
	return &reportedBlock{&ui.UsageError{Headline: headline, Cause: strings.TrimRight(reason, "\n"), Rows: rows}}
}

// reportedBlock is a failure block already on the terminal. It never unwraps to its UsageError, which
// the dispatcher would draw a second time.
type reportedBlock struct{ block *ui.UsageError }

func (e *reportedBlock) Error() string        { return e.block.Headline }
func (e *reportedBlock) Is(target error) bool { return target == ui.ErrReported }

// runtimeTitle is a container runtime's name as a person writes it — "Docker", "Apple
// container" — for the prose coop speaks about it. An explicit COOP_RUNTIME pointing at something
// else keeps its own spelling: coop does not know a nicer name for it.
func runtimeTitle(name string) string {
	// An explicit COOP_RUNTIME can be an absolute path to the same program, and the person who
	// set it still calls it Docker.
	switch filepath.Base(name) {
	case "docker":
		return "Docker"
	case "container":
		return "Apple container"
	}
	return name
}

// runtimeUnavailable reports whether err is the container runtime being installed but not
// answering — the one failure whose remedy is "start it", not "fix your command".
func runtimeUnavailable(err error) bool { return errors.Is(err, runtime.ErrDaemonUnavailable) }

// runtimeUnavailableReason is the reason slot for a runtime that did not answer. When DOCKER_HOST or
// DOCKER_CONTEXT is set it names that as the likely cause: a wrong one makes a running Docker look
// stopped, and "start Docker" alone would send the reader to the wrong fix.
func runtimeUnavailableReason(name string, err error) string {
	reason := runtimeTitle(name) + " is unavailable."
	switch {
	case errors.Is(err, runtime.ErrDaemonDenied):
		return "Your user may not use " + runtimeTitle(name) + "."
	case errors.Is(err, runtime.ErrDaemonSlow):
		return sentence(runtime.ErrDaemonSlow.Error())
	case errors.Is(err, runtime.ErrAppleStatus):
		return sentence(runtime.ErrAppleStatus.Error())
	}
	if selection := runtime.DaemonSelection(); filepath.Base(name) == "docker" && selection != "" {
		reason += " " + selection + " is set; check that it names a running Docker."
	}
	return reason
}

// runtimeUnavailableAction is the next step for that reason, ending in what to do afterwards.
func runtimeUnavailableAction(name string, err error, then string) string {
	switch {
	case errors.Is(err, runtime.ErrDaemonDenied):
		return "Add your user to the docker group, sign out and in again, then " + then + "."
	case errors.Is(err, runtime.ErrDaemonSlow):
		return "Wait for " + runtimeTitle(name) + " to start, or restart it, then " + then + "."
	case errors.Is(err, runtime.ErrAppleStatus):
		return "Install an Apple Container 1.x release from 1.7.1, run container system start, then " + then + "."
	}
	return "Start " + runtimeTitle(name) + ", then " + then + "."
}

// servicesUnsupportedReason and servicesUnsupportedAction are the block for a runtime that answers but
// cannot run project services.
func servicesUnsupportedReason(rt runtime.Runtime) string {
	if err := rt.AppleUnsupported(); err != nil {
		return sentence(firstLine(err))
	}
	return runtimeTitle(rt.Name) + " isn't ready to run project services."
}

func servicesUnsupportedAction(rt runtime.Runtime, then string) string {
	if rt.AppleUnsupported() != nil {
		return "Once that is done, " + then + "."
	}
	return "Run coop doctor to check the runtime."
}

// firstLine is the one sentence of a runtime/OS error worth putting in a reason slot: a bounded,
// single line. A compose or Docker failure can arrive with a page of diagnostics attached — that
// page is already on the terminal as the runtime's own output, and repeating its tail inside the
// block turns a readable outcome into a wall.
func firstLine(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(err.Error())
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = strings.TrimSpace(msg[:i])
	}
	return msg
}

// pathReason renders a filesystem failure as the one sentence a reason slot holds: what coop was
// doing ("read", "create"), the path made repo-relative so it reads like the rest of the report,
// and the OS's own cause. The verb belongs to the caller — a scaffold that could not CREATE a file
// and a scan that could not READ one are different facts, and saying the wrong one sends the
// reader to the wrong place.
func pathReason(repo, verb string, err error) string {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		shown := pathErr.Path
		if rel, relErr := filepath.Rel(repo, pathErr.Path); relErr == nil && !strings.HasPrefix(rel, "..") {
			shown = filepath.ToSlash(rel)
		}
		return fmt.Sprintf("Could not %s %s: %s.", verb, shown, pathErr.Err)
	}
	return sentence(err.Error())
}

// sentence renders a reason as a sentence: capitalised, ending in a period. Go errors are lower
// case and unpunctuated by convention; a reason slot is prose a person reads.
func sentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = prose.Start(s)
	if !strings.HasSuffix(s, ".") && !strings.HasSuffix(s, "!") && !strings.HasSuffix(s, "?") {
		s += "."
	}
	return s
}
