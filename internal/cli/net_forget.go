package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/ui"
)

func parseNetForgetArgs(args []string) (string, error) {
	const command, usage = "coop net forget", "coop net forget [--project <path>]"
	project := ""
	for i := 0; i < len(args); i++ {
		name, value, inline := strings.Cut(args[i], "=")
		if name != "--project" {
			if !strings.HasPrefix(args[i], "-") {
				return "", ui.UnexpectedArgument(args[i], command, usage)
			}
			return "", unknownOptionErr(args[i], command, []string{"--project"})
		}
		if project != "" {
			return "", ui.RepeatedOption("--project", command)
		}
		if !inline {
			i++
			if i == len(args) || strings.HasPrefix(args[i], "-") { // an option, not a folder: --project=<path> takes any name
				return "", ui.MissingOptionValue("--project", command, "coop net forget --project ~/Projects/old-app")
			}
			value = args[i]
		}
		if value == "" {
			return "", ui.MissingOptionValue("--project", command, "coop net forget --project ~/Projects/old-app")
		}
		project = value
	}
	return project, nil
}

// cmdNetForget drops ONE project's remembered approval. It is `coop approve`
// in reverse and asks the same way, at a terminal — but it is not an
// `rm`: what it removes can be remembered again by approving again, and a run
// that finds no approval asks for one instead of reaching further. So it never
// claims the deletion cannot be undone.
func (a *app) cmdNetForget(args []string) (int, error) {
	path, err := parseNetForgetArgs(args)
	if err != nil {
		return 2, err
	}
	if path == "" {
		// No --project means this project, resolved the way coop approve
		// resolves it. A gone checkout has no git top level, which is why
		// --project exists at all.
		if path, err = netApprovalProject(a.cfg.RepoOverride); err != nil {
			return 1, err
		}
	}
	if path, err = filepath.Abs(path); err != nil {
		return 1, err
	}
	var confirm func(string) bool // nil: nobody is there to answer
	if ui.IsTerminal(os.Stdin) && ui.IsTerminal(os.Stderr) {
		confirm = func(prompt string) bool {
			fmt.Fprintln(os.Stderr)
			return ui.Confirm(prompt, false)
		}
	}
	return forgetProject(context.Background(), path, confirm)
}

// forgetProject is `coop net forget` for the project at path. confirm asks the person there; nil
// means no terminal, which is refused only once there is something to remove, so a run with
// nothing saved says so wherever it runs.
func forgetProject(ctx context.Context, path string, confirm func(string) bool) (int, error) {
	review, err := box.ReviewProjectNetworkForget(path)
	if err != nil {
		return 1, err
	}
	if review.Approval() == nil && len(oldForgetFiles(review)) == 0 {
		if err := review.Close(); err != nil {
			return 1, err
		}
		if !review.Gone() {
			ui.Note("%s", netForgetNothing)
			return 0, nil
		}
		// Nothing tells a path that never held a project from a symlink whose folder is gone too.
		ui.Note("No network approval is saved for %s.", ui.SafeInline(path))
		ui.Detail("If it was a symlink, its approval belongs to the folder it pointed to: forget that folder instead.")
		return 0, nil
	}
	if confirm == nil {
		if err := review.Close(); err != nil {
			return 1, err
		}
		return 1, netTerminalOnly("coop net forget")
	}
	err = confirmNetForget(ctx, review, os.Stderr, func() bool {
		if review.Inherited() {
			return confirm(fmt.Sprintf("Stop inheriting network approval in %s? The main checkout keeps its approval.", ui.SafeInline(review.Path())))
		}
		return confirm(netForgetPromptForPath(review.Path()))
	})
	declined := errors.Is(err, errNetDeclined)
	if declined {
		err = nil
	}
	err = errors.Join(err, review.Close())
	// No is an answer, so the run says what was kept without an error marker; but the reset asked
	// for did not happen, so it exits 1, as a declined coop approve does.
	if declined && err == nil {
		ui.Note("%s", netForgetCancelled)
		return 1, nil
	}
	return reportNetChange(err, netForgetSuccessForPath(review.Path()))
}

// errNetDeclined is a confirmation answered "no". It carries no message of its
// own: the caller says what was kept.
var errNetDeclined = errors.New("declined")

// The question and the answer carry what withdrawing costs — the next run waits
// for a fresh approval — so the review above them can be the approval itself.
const (
	netForgetTitle     = "This resets this project's network approvals."
	netForgetCancelled = "Cancelled. Network approvals were kept."
	netForgetNothing   = "No network approval is saved for this project."
	netForgetRestore   = "To restore approval:"
	netForgetOld       = "These records, filed by an older co:op, are removed with it:"
	netForgetGone      = "The project folder no longer exists."
	netForgetEffect    = "It does not change .agent/project.yaml."
)

func netForgetPromptForPath(path string) string {
	return fmt.Sprintf("Remove the network approval for %s?", ui.SafeInline(path))
}

func netForgetSuccessForPath(path string) string {
	return fmt.Sprintf("Network approval removed for %s", ui.SafeInline(path))
}

// netForgetReview is what the confirmation needs: the approval it would remove,
// whether the project is gone, and one commit that consumes it.
type netForgetReview interface {
	Approval() *networkstate.Approval
	Gone() bool
	Commit(context.Context) error
}

// oldForgetFiles are the records an older coop filed, which a review that has them also removes.
func oldForgetFiles(review netForgetReview) []string {
	if old, ok := review.(interface{ OldFiles() []string }); ok {
		return old.OldFiles()
	}
	return nil
}

func confirmNetForget(ctx context.Context, review netForgetReview, out io.Writer, confirm func() bool) error {
	old := oldForgetFiles(review)
	if review.Approval() == nil && len(old) == 0 {
		return errors.New("there is nothing to forget for this project")
	}
	var b strings.Builder
	p := ui.For(os.Stderr)
	fmt.Fprintf(&b, "%s\n", p.Bold(netForgetTitle))
	// A checkout that is gone is why this command takes a path at all: say so
	// before the effect, since the usual "edit the file instead" does not
	// apply to a project that no longer has one.
	if review.Gone() {
		fmt.Fprintf(&b, "\n%s\n", netForgetGone)
	}
	if len(old) > 0 {
		fmt.Fprintf(&b, "\n%s\n", netForgetOld)
		for _, name := range old {
			fmt.Fprintf(&b, "  %s\n", name)
		}
	}
	fmt.Fprintf(&b, "\n%s\n\n%s\n  %s\n", netForgetEffect, netForgetRestore, p.Cyan("coop approve"))
	if _, err := io.WriteString(out, b.String()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !confirm() {
		return errNetDeclined
	}
	return review.Commit(ctx)
}
