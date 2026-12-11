package ui

import (
	"errors"
	"fmt"
	"strings"
)

// An interactive launch narrates its host-side work as SECTIONS a person reads top to bottom —
// `Protecting secrets`, `Internet access`, `Starting Codex` — before the agent's own output
// begins. The invocation already says coop is speaking, so a section heading is bold and
// unprefixed, as every Note line is, even after agent output. See command-output-tiers.

// Section prints a bold section heading, preceded by a blank line so consecutive sections read
// as separate paragraphs (the same shape Steps uses for its header).
func Section(title string) {
	emit(fmt.Sprintf("\n%s%s%s\n", cBold, title, cReset))
}

// Heading is Section for the FIRST one in a sequence: the same bold title with no blank line in
// front of it, because there is nothing above it to separate it from. A narration keeps its own
// "have I opened a section yet" answer and calls Heading once, then Section — rather than opening
// every command's output with a stray empty line.
func Heading(title string) {
	emit(fmt.Sprintf("%s%s%s\n", cBold, title, cReset))
}

// SectionAside is Section with a plain fact after the bold title, such as how long the step took:
// "Starting Claude Code · setup took 6s". HeadingAside is the same for the first section.
func SectionAside(title, aside string) {
	emit(fmt.Sprintf("\n%s%s%s · %s\n", cBold, title, cReset, aside))
}

func HeadingAside(title, aside string) {
	emit(fmt.Sprintf("%s%s%s · %s\n", cBold, title, cReset, aside))
}

// Pass prints a section result that succeeded: an indented green ✓ and the plain result text.
// Only the mark is colored — the sentence stays in the normal foreground.
func Pass(format string, a ...any) {
	emit(fmt.Sprintf("  %s✓%s %s\n", cGreen, cReset, fmt.Sprintf(format, a...)))
}

// Caution prints a section result that a person should notice without it being a failure: an
// indented yellow ⚠ and the plain text.
func Caution(format string, a ...any) {
	emit(fmt.Sprintf("  %s⚠%s %s\n", cYellow, cReset, fmt.Sprintf(format, a...)))
}

// Fail ends a section with its failure: the red ✗ headline indented like every other result,
// then, after a blank line, the concrete reason six spaces further in, and — when there is one —
// the remedy one level under the section after another blank line. Reason and remedy stay in the
// normal foreground: a dim reason is too easy to miss, and it is the one thing the person must
// read. A multi-line reason keeps every line at the same depth.
func Fail(headline, reason, remedy string) {
	var b strings.Builder
	fmt.Fprintf(&b, "  %s✗ %s%s\n", cRed, safeText(headline), cReset)
	if reason != "" {
		b.WriteString("\n")
		for _, line := range strings.Split(strings.TrimRight(safeText(reason), "\n"), "\n") {
			b.WriteString("        " + line + "\n")
		}
	}
	if remedy != "" {
		b.WriteString("\n    " + safeText(remedy) + "\n")
	}
	emit(b.String())
}

// block is coop's TOP-LEVEL problem shape, the same geometry a rejected input gets (see
// UsageError.Render): a leading blank line, the marked headline, the concrete cause six spaces in
// between blank lines, then the aligned action rows two spaces in. Fail is the nested form, for a
// failure INSIDE a launch section; this one stands on its own, after arbitrary agent output.
func block(paint func(string) string, mark, headline, cause string, rows [][2]string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n%s\n", paint(mark+" "+safeText(headline)))
	if cause != "" {
		b.WriteString("\n")
		for _, line := range strings.Split(strings.TrimRight(safeText(cause), "\n"), "\n") {
			b.WriteString("      " + line + "\n")
		}
	}
	if len(rows) > 0 {
		w := 0
		for _, r := range rows {
			if n := len([]rune(r[0])); n > w {
				w = n
			}
		}
		b.WriteString("\n")
		for _, r := range rows {
			fmt.Fprintf(&b, "  %s%s %s\n", r[0], strings.Repeat(" ", w-len([]rune(r[0]))), safeText(r[1]))
		}
	}
	return b.String()
}

// Alert is a top-level amber block on coop's own stream: something a person must read and act on,
// but the command did not fail. rows are label → command pairs ({"Continue:", "coop loop claude"}),
// aligned on the label.
func Alert(headline, cause string, rows ...[2]string) {
	emitLines(block(Yellow, "⚠", headline, cause, rows))
}

// AlertBlock and FailureBlock return those blocks as TEXT, for a view that owns its own stream (a
// review dossier on stdout) and must color against that stream rather than stderr.
func AlertBlock(p Palette, headline, cause string, rows ...[2]string) string {
	return block(p.Yellow, "⚠", headline, cause, rows)
}

func FailureBlock(p Palette, headline, cause string, rows ...[2]string) string {
	return block(p.Red, "✗", headline, cause, rows)
}

// Failure is the red form of Alert: the operation did not do what was asked. The cause is the
// concrete reason, never a restatement of the headline.
func Failure(headline, cause string, rows ...[2]string) {
	emitLines(block(Red, "✗", headline, cause, rows))
}

// emitLines writes a multi-line block ONE line at a time, so a live region (the loop's progress
// bar) positions each line itself instead of receiving a block it cannot place.
func emitLines(s string) {
	for _, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		emit(line + "\n")
	}
}

// ErrReported marks an error that has already been rendered in full — a failed section, say —
// so the dispatcher's fallback "✗ …" line does not repeat it. Wrap with Reported; the original
// error stays reachable through errors.Is/As, so a cancellation is still a cancellation.
var ErrReported = errors.New("already reported")

// ErrJSONWritten marks an error from a --json command that already wrote its JSON, which names the
// failure: the error is still shown on stderr, and no second JSON document follows on stdout.
var ErrJSONWritten = errors.New("JSON output already written")

// JSONWritten marks err with ErrJSONWritten and keeps its message.
func JSONWritten(err error) error { return jsonWritten{err} }

type jsonWritten struct{ error }

func (e jsonWritten) Unwrap() []error { return []error{e.error, ErrJSONWritten} }

// Reported returns err marked as already rendered. A nil error stays nil.
func Reported(err error) error {
	if err == nil {
		return nil
	}
	return reportedError{err}
}

type reportedError struct{ err error }

func (e reportedError) Error() string        { return e.err.Error() }
func (e reportedError) Unwrap() error        { return e.err }
func (e reportedError) Is(target error) bool { return target == ErrReported }
